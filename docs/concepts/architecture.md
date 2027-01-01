# Architecture

k8s-sustain is split into three independent components that run as separate processes (different container args in the same image):

```mermaid
flowchart LR
    subgraph ks["k8s-sustain (one image, three processes)"]
        direction TB
        C["<b>controller</b><br/>watches Policy objects,<br/>reconciles Ongoing workloads"]
        W["<b>webhook</b><br/>intercepts Pod CREATE,<br/>injects OnCreate resources"]
        D["<b>dashboard</b> (optional)<br/>policies, metrics, simulator"]
    end
    subgraph cluster["Cluster state"]
        direction TB
        API[("Kubernetes API server")]
        WLR[("WorkloadRecommendation<br/>cache objects")]
        PROM[("Prometheus<br/>k8s_sustain:* recording rules")]
    end
    WL["Deployments · StatefulSets · DaemonSets<br/>Argo Rollouts · CronJobs · Jobs · Pods"]

    C -->|"list · resize · evict"| API
    C -->|"write"| WLR
    C -->|"percentile queries"| PROM
    W -->|"get Policy · owner chain"| API
    W -->|"read · create stub"| WLR
    D -->|"read only"| API
    D -->|"usage charts"| PROM
    API --- WL
```

## Controller (`k8s-sustain start`)

The controller is a standard [controller-runtime](https://github.com/kubernetes-sigs/controller-runtime) reconciler that watches `Policy` objects.

**Reconcile loop:** a `Policy` event (create, spec change, deletion, periodic requeue) takes an **inventory** of the identities the policy can govern, then runs one pass over them in three phases in order — **claim**, **computation**, **application** — which reports, per identity, its outcome and what happened to each of its workloads. The policy's health series, `Ready` condition and next requeue are derived from that report. Only computation talks to Prometheus. Independent `Policy` objects reconcile in parallel, bounded by `--policy-concurrency-limit` (default 10) — a separate knob from the per-workload fan-out inside the computation phase.

The controller requeues after `--reconcile-interval` (default `5m`), or sooner when a workload's retry falls due first (see [Application](#application)) or when a [maintenance window](update-modes.md#maintenance-windows) that a change waits for opens.

### Inventory

`internal/inventory` turns workload objects into **identities** — one namespace, kind and name, possibly spanning several objects under [owner-name grouping](../guides/standalone-pods-and-grouping.md) — and is the only place that does. The dashboard reads identities from it too, so both apply the same rules:

- **Members** are the live objects of an identity. A finished standalone Job and a CronJob's Jobs are never members; a bare pod is one when it has no controller owner and a valid `k8s.sustain.io/owner-name`
- Each member is **governed** by the Policy it opts into (see [resolution order](../reference/annotation.md#resolution-order)) when that Policy exists, manages its kind and its selector matches it — its namespace and its pod template's labels. `internal/governance` makes that decision, for the webhook and the OOM watcher too
- An identity is governed by its members' Policy when they agree, and is **Conflicted** when they name different Policies — then no Policy governs it (see [Conflicted identities](workload-recommendations.md#conflicted-identities))
- An identity with no member left but a `WorkloadRecommendation` is **Departed**; its Policy is the one its `WorkloadRecommendation` names, while that Policy still covers its namespace and kind
- Its containers are the union of its governed members' containers (the newest member's declaration wins for a name several declare), and its age runs from its earliest member or from its `WorkloadRecommendation`'s creation, whichever is older

A reconcile reads only the namespaces in `selector.namespaces` (all when empty) and the kinds the policy manages. Every member of an identity shares its namespace and kind, so the narrowed read still sees whole identities. Reads go through the controller's informer cache.

### Claim

For every live identity the policy governs, claim its `WorkloadRecommendation`: create it when missing, or adopt it (its `spec.policy` and policy label become this Policy's), replace its `status.observedResources` snapshot when it differs from the members' containers, and clear `status.departed`. Only the governing Policy claims it, so two Policies never rewrite the same object back and forth. An adopted object keeps the previous Policy's Recommendation, which the webhook withholds until this Policy computes its own.

The claim issues **no Prometheus queries**, so expect one `WorkloadRecommendation` per governed identity from the first reconcile onward, most of them briefly empty.

### Computation

The work-list is **every identity the policy governs**, Departed ones included, so an identity with no live member — a completed Job, a bare-pod group between runs — is still recomputed on every cycle. A Conflicted identity is not on it.

- Set aside workloads in retry backoff from a previous transient failure. The decision is taken once, before the fetch, and holds until the application phase; an identity whose every workload is set aside is not fetched
- Fetch every other identity's Prometheus inputs in **one batched call per policy** (see [Recommendation Pipeline](recommendation-pipeline.md#how-the-data-is-fetched)) — a handful of queries for the whole policy instead of several per workload. Every kind batches identically, including `Job` and `Pod`. While it runs, detect the autoscalers (HPA / KEDA `ScaledObject`) targeting each member — read-only, no patches — a few namespaces at once, and read what the nodes each pod can land on hold, which requests are [fitted](recommendation-pipeline.md#node-fit) to — from Nodes and Pods, at most once a minute — and the LimitRanges of each namespace, which a recommendation is [kept within](recommendation-pipeline.md#limitranges)
- Compute the fetched identities in parallel (bounded by `--workload-concurrency-limit`, default 5): a per-container recommendation with its [trace](recommendation-pipeline.md#trace) (see [Recommendation Pipeline](recommendation-pipeline.md)), and for a DaemonSet one more per [node size](recommendation-pipeline.md#variants), stored beside it
- Each identity leaves this pass with one outcome: a recommendation, too young, no data, fetch failed, or not fetched
- The unit is the **identity**, not the workload object: a group of workloads sharing an owner-name produces one computation and one write, against the union of the members' containers
- Record the result in the `WorkloadRecommendation` in one status write, regardless of update mode and before any pod is touched — this keeps `OnCreate` workloads visible on the dashboard and is the webhook's only source of recommendations at admission (it never queries Prometheus itself). An unchanged result costs no write
- The record holds the outcome in `status.outcome` (`Computed`, `NoData`, `TooYoung`, `FetchFailed`) and whether the identity is departed in `status.departed`. A `Computed` outcome also stores the Recommendation and the Policy that computed it (`status.computedBy`); any other outcome keeps the last Recommendation, and a `Computed` one keeps the stored value of each [resource it had no data for](workload-recommendations.md#a-resource-without-data) — a last-known-good is never overwritten for lack of data. The identity is recomputed on the next cycle and converges as soon as Prometheus has enough history
- A **departed** identity stops here. It is computed and cached so the webhook can inject it into that identity's *next* pod, but there are no running pods to align

Departed refreshes are counted in `k8s_sustain_wlr_refresh_total{namespace, owner_kind, outcome}`; see [Metrics](../reference/metrics.md#k8s_sustain_wlr_refresh_total).

A Conflicted identity is only recorded: `status.outcome: Conflicted` on its `WorkloadRecommendation`, whose `spec.policy` and Recommendation stay as the last governing Policy left them.

### Application

Only the governed members of live identities in `Ongoing` mode are applied, and only when the identity's result was recorded: an identity whose `WorkloadRecommendation` could not be claimed or written is left alone that cycle and counted as failed, because the replacement pods of an eviction read the stored Recommendation at admission and would start on template resources. `OnCreate`-mode workloads stop after computation — the recommendation is cached but never applied by the controller, because resource injection at pod creation is the webhook's job — and a departed identity has no pods to apply anything to, so it stopped in the previous phase.

- If recommend-only is in effect, log the recommendation and skip patching — see [Recommend-only mode](update-modes.md#recommend-only-mode)
- Recycle stale running pods: in place through the `pods/resize` subresource on k8s ≥ 1.33, PDB-respecting eviction otherwise, with the webhook injecting the latest resources into replacement pods. A change to limits alone, or a request increase below the upsize threshold, is resized in place or waits for the pod's replacement, never evicted — see [Changes that never evict a pod](in-place-updates.md#changes-that-never-evict-a-pod). Only pods owned by the member are touched, and its last Ready pod is not evicted unless the Policy says so — see [Eviction safeguards](update-modes.md#eviction-safeguards)
- CronJob, Job and bare-pod pods are resized in place only, never evicted — see [Kinds that are never evicted](in-place-updates.md#kinds-that-are-never-evicted)
- Under owner-name grouping, every member is applied independently against the identity's one shared recommendation, narrowed to the containers that member actually declares
- Emit `ResourcesUpdated` events on the workload object **only when at least one pod was actually resized in place or evicted** in that reconcile, one per action: one for the pods resized in place (action `Resize`), one for the pods evicted (action `Evict`), both when a reconcile does both, and also when the reconcile fails after it changed pods. The workload's pod template is never patched, so it permanently differs from the recommendation — a reconcile that finds every pod already at target stays silent. Each message says what was done and names the containers whose resources changed (`Resized pods in place to the recommended resources for containers: app`, `Evicted pods to replace them with the recommended resources for containers: app`); the pods are named in the controller log, and the applied values are on each pod's own `ResizeStarted` event
- Kubernetes counts a repeated event instead of storing it again: an event with the type, reason and action of an earlier one about the same unchanged object, emitted less than 6 to 12 minutes after its last occurrence, only advances that Event's `series.count` and `lastObservedTime`, and its message stays the first one. So no message of the controller holds a number that differs from one occurrence to the next (a pod count, an attempt, a time), and resizing and evicting, which differ by their action, are never folded into one Event
- On transient failure (Prometheus error or timeout, API 5xx, 404 Not Found, 409 Conflict or 429), back the workload off exponentially (30s base, doubling with each consecutive transient failure, 5min cap) and emit a `ReconciliationRetryScheduled` warning event on the workload at every attempt, naming the step that failed and its error. The attempt and the time of the retry are in the controller log. The policy's next reconcile is scheduled for the earliest such retry when it comes before `--reconcile-interval`, so a retry runs when it is due
- On permanent failure (an API rejection such as 403, 401 or Invalid, typically missing RBAC on `pods/eviction` or `pods/resize`, or a workload the controller refuses to apply to, such as one without a UID or a valid selector), emit a `ReconciliationFailed` warning event once, when the workload enters the failure, and retry it on every reconcile without backoff, so a fix is picked up without a restart
- A workload whose last failure, transient or permanent, has not been followed by a success is **Blocked**, and so is its identity. A workload left alone because its identity's recommendation could not be stored counts as a failure of the `store` step. Only shutdown, never a timeout of a single call, ends a reconcile without counting its failures
- The policy is `Ready` only when no workload failed this reconcile and none of its identities is Blocked, including those whose workloads this reconcile set aside in backoff (see [Policy status](../reference/policy.md#status)). The controller's own status writes do not trigger a reconcile; only a new `generation` (a spec change or a deletion), the interval, a due retry, a live OOM kill or a [surge](#surge-watcher) does

Up to `--policy-concurrency-limit` policies (10 by default) fetch at once, each running up to 8 shard queries concurrently, more while a failed shard is re-queried one identity at a time — enough to burst well past Prometheus's own `--query.max-concurrency` (default 20, shared with every other consumer of that server: Grafana dashboards, alerting rules). `--prometheus-max-inflight` (default 8) is a separate, global cap on concurrent Prometheus queries across the whole controller process — it throttles the client itself rather than the fan-out, so it protects Prometheus even if the concurrency limits are turned up.

### Pod OOM watcher

A second controller-runtime reconciler runs alongside the Policy reconciler and watches `Pod` objects cluster-wide, filtered by a local event predicate to those carrying the `k8s.sustain.io/policy` annotation OR showing an OOM kill. It exists to close the multi-minute latency window between an OOM kill and the next recording-rule-driven reconcile (kube-state-metrics scrape → Prometheus scrape → 1m rule evaluation → 5–10m reconcile interval).

It counts the same kills as the [`k8s_sustain:container_oom_kills`](../reference/recording-rules.md#k8s_sustaincontainer_oom_kills) recording rule: a container whose last termination is `OOMKilled`, which restarted after the kill, or, in a pod whose `restartPolicy` is `Never`, a container whose current termination is `OOMKilled`. A container that will restart is counted by its restart alone, even while its status still shows the kill as its current state. When it sees a kill not already handled, the watcher decides which Policy governs the pod, through the same `internal/governance` decision as every other reader, and, if one does:

- Resolves the pod's top-level workload owner and records the kill in an in-memory cache keyed by `(namespace, ownerKind, ownerName, container)`, deduplicated by restart count and termination time. When the owner cannot be read (its ReplicaSet or Job Get fails), it records nothing and handles the kill again on the pod's next status event or on a retry, whichever comes first: a terminated `restartPolicy: Never` pod may get no further event. The retry waits as long as the kill has waited so far, at least 5 seconds, and stops once the kill is 30 minutes old
- Records the memory limit the kubelet had actually applied to the container (`ContainerStatus.Resources`, falling back to the pod spec), so the recommender has a bump anchor before Prometheus surfaces the OOM-time limit
- Enqueues the governing Policy for immediate reconcile via a `source.Channel` wired into the Policy reconciler's work queue, and counts the kill in `k8s_sustain_oom_observed_total`. A kill of a pod no Policy governs — one whose Policy does not select it, say — is neither recorded, nor counted, nor triggers anything.

The controller's recommendation inputs merge the cache's kills into each identity's OOM inputs after the Prometheus fetch, and the [OOM floor signal](recommendation-pipeline.md#signals) reads them together with the Prometheus 24h window: a kill the watcher saw in the last 30 minutes counts as a recent OOM for that container only — equivalent to the per-container `workload_oom_24h` recency signal — and feeds the OOM-floor stage of the [Recommendation Pipeline](recommendation-pipeline.md#stages). The math and bump factor are unchanged — the watcher only makes the trigger and the signal source fresher.

**Operational notes.** The cache is in-memory and lives only for the lifetime of the controller process; it keeps a kill for the same 30 minutes the OOM floor counts it as recent. On restart, the 24h Prometheus history (`k8s_sustain:workload_oom_24h`, `k8s_sustain:container_oom_limit_24h:bytes`) repopulates the floor on the next reconcile. The watcher is leader-elected like other controllers — non-leaders idle.

### Surge watcher

A [surge](recommendation-pipeline.md#surge) is read by a pass, and a pass runs every `--reconcile-interval`: a rise the signal reads after 9 minutes would wait up to 5 more for its request. The surge watcher starts the pass instead. It runs in the controller, on the leader, and asks Prometheus once a minute, in one instant query for the whole cluster and both resources, which containers hold a level above the request their pods run with:

- on CPU, the level the busiest started replica has held for 9 of the last 11 minutes ([`k8s_sustain:workload_held_pod_cpu:cores`](../reference/recording-rules.md#k8s_sustainworkload_held_pod_cpucores)), so a spike or a pod's start triggers nothing; on memory, the busiest replica's working set
- against the highest request among the identity's pods ([`k8s_sustain:container_cpu_requests_by_workload:cores`](../reference/recording-rules.md#k8s_sustaincontainer_cpu_requests_by_workloadcores) and its memory counterpart)
- by more than 20%, and by more than 10m CPU or 15Mi memory, the defaults of [`upsizeThreshold.minIncrease`](../reference/policy.md#upsize-threshold). Below that, headroom absorbs the rise and the regular pass follows it. A container whose pods run without a request of the resource has none to be above

For each such container the watcher reads the identity's [`WorkloadRecommendation`](workload-recommendations.md) and sends the Policy it names (`spec.policy`) to the Policy reconciler, on the channel the [OOM watcher](#pod-oom-watcher) uses. It reads no Policy and no workload. An identity without a `WorkloadRecommendation`, and a [Conflicted](workload-recommendations.md#conflicted-identities) one, are skipped.

The same query returns a second condition: a container [capped](recommendation-pipeline.md#capped) at the limit its pods run with, which is slowed, or close to a kill, until a pass raises that limit:

- capped now ([`k8s_sustain:container_cpu_capped_limit:cores`](../reference/recording-rules.md#k8s_sustaincontainer_cpu_capped_limitcores) and its memory counterpart), at the highest limit among the identity's capped pods
- with 1.2 times that limit above the highest limit among the identity's pods ([`k8s_sustain:container_cpu_limits_by_workload:cores`](../reference/recording-rules.md#k8s_sustaincontainer_cpu_limits_by_workloadcores) and its memory counterpart). A container whose pods already declare the raised limit, which the kubelet has yet to apply, is left out
- its level is the limit it is capped at. It sends its Policy again only when it is capped at a limit more than 10% above the recorded one, which every raise is: a container the [ceiling](recommendation-pipeline.md#capped) holds, one that fills any limit, and one whose Policy sets `whenCapped: Ignore` stay capped at the same limit, and start one pass instead of one every 2 minutes

A triggered pass is a whole pass of the Policy. It takes the place of the pass the Policy was waiting for, and the next regular one comes a `--reconcile-interval` after it. It cannot help every container above its request or capped at its limit: a kind in `OnCreate` mode is never resized, a request can be held by `maxAllowed`, the [node fit](recommendation-pipeline.md#node-fit) or a LimitRange, a surge adds nothing on a resource the identity's autoscaler scales on, a resize can stay deferred. So a container starts a pass once per level it reaches, not once per minute:

- The watcher remembers the level each container was at when its Policy was last sent, per resource and per condition. A container sends its Policy when it has no such record, or when its level is more than 20% above the recorded one for a surge, more than 10% for a cap
- Sending a Policy records every container of that Policy in either condition at that minute, whichever of them rose: the pass covers them all
- A Policy is sent at most once per 2 minutes. A container held back by that is not recorded, and sends its Policy a minute later
- A record lasts while its container stays in its condition and one hour after, so a level that crosses the threshold back and forth, or a container capped on and off at one limit, starts one pass. It is never lowered
- The records are in memory. After a controller restart, each Policy with a container in either condition gets one pass
- A trigger that finds the channel full is dropped and asked again a minute later. A query that fails is counted in `k8s_sustain_surge_watch_failures_total` and asked again a minute later. A triggered pass that fails is not retried by the watcher: the regular pass follows within the interval

The watcher is on by default (`--surge-trigger`). It is not started under `--recommend-only`, nor on a cluster without [in-place resize](in-place-updates.md): there the answer to a rise is an eviction, which the regular pass still makes and nothing hurries. Each pass it starts is counted in [`k8s_sustain_surge_triggers_total`](../reference/metrics.md#surge-watcher).

**Cost.** The watcher's own query reads eight recording rules as instant vectors. A triggered pass fetches the inputs of every identity of its Policy, like any pass, so the trigger weighs most on a Policy with many identities: at most one more pass per 2 minutes, and only while its containers keep reaching new levels.

## Admission Webhook (`k8s-sustain webhook`)

The webhook is a [mutating admission webhook](https://kubernetes.io/docs/reference/access-authn-authz/admission-controllers/#mutatingadmissionwebhook) that intercepts `pods/CREATE` requests.

**Admission flow:**

1. Pod creation request arrives at the API server
2. API server calls `POST /mutate` on the webhook service
3. The webhook first **decides**, from reads alone, what admitting the pod does. The decision ends in one reason from a closed set (a governance refusal, a verdict that injects nothing, `no-container-matches`, `recommend-only`, `at-recommendation`, `over-quota`, `injected`, or a failed read), logged with the admission:
    - which Policy governs the pod, as the controller decides it (`internal/governance`): it resolves the pod's policy (see [resolution order](../reference/annotation.md#resolution-order)), checks the Policy exists and its selector accepts the pod's namespace and labels, resolves the pod's owner chain to determine the workload kind (`Pod → ReplicaSet → Deployment` or `Argo Rollout`, `Pod → Job → CronJob` or `Pod → Job` for a standalone Job, `Pod → StatefulSet / DaemonSet`; a `k8s.sustain.io/owner-name` annotation replaces the resolved name, and on a pod with no controller owner makes it a `Pod`-kind identity, see [Standalone Pods & Identity Grouping](../guides/standalone-pods-and-grouping.md)), and checks that the Policy manages that kind at all. Both `OnCreate` **and** `Ongoing` inject — otherwise an `Ongoing` pod would start on template resources and wait for a resize it does not need
    - reads the `WorkloadRecommendation` the controller already cached for that workload — the webhook itself never queries Prometheus — and takes `wlrcache.Read`'s [verdict](workload-recommendations.md#admission-behaviour) on it: inject, or why not. A Recommendation is injected only into pods of the Policy that computed it, and only before the [`servableUntil`](workload-recommendations.md#how-long-a-recommendation-is-served) the controller stamped on it: the staleness budget past its last computation, or the retention window for a departed or Conflicted identity
    - narrows the Recommendation to the containers present in this pod, matched by name (its init containers too unless `excludeInitContainers`), and works out the resources to set on each. A container that already has resources set is *not* skipped — the patch replaces whatever the template specified — and a request is never written above its limit: where the pod's limit is below the recommended request, the limit is raised to the request
    - withholds the injection under recommend-only, and when the namespace's ResourceQuotas have no room for the pod with the recommendation (`over-quota`): the API server would refuse the pod, which it may accept as declared
4. It runs the one effect a decision can call for: when there is **no object at all**, or a departed identity's snapshot lacks one of the pod's containers, it asks for a stub `WorkloadRecommendation` on a detached goroutine, so the controller computes one for the next pod of this workload
5. It responds through one responder, which always allows the pod: an RFC 6902 JSON Patch carrying the resources of an injected admission, and no patch at all otherwise. The webhook never writes anything but container resources; the `k8s.sustain.io/owner-name` annotation is read from the pod, by every reader and by the recording rules through kube-state-metrics, never copied to a label
6. The API server applies the patch before persisting the pod

The webhook **fails open** on every path. A failed read, an undecodable pod, even a panic anywhere once the pod is decoded, while deciding or while running and logging what was decided (recovered and counted on [`k8s_sustain_webhook_panic_total`](../reference/metrics.md#k8s_sustain_webhook_panic_total)), ends in a pod allowed unmutated rather than a 500, which a `failurePolicy: Fail` would turn into a rejection; if the webhook is unreachable, `failurePolicy: Ignore` (the default) admits the pod unchanged. See [Admission behaviour](workload-recommendations.md#admission-behaviour) for each outcome.

**Latency budget.** The handler is bounded by a hard 4s deadline on the admission context (under the apiserver's 5s `MutatingWebhookConfiguration` timeout). The only outbound work in the admission path is a handful of Kubernetes API reads, and the 4s are split by where they go. `Policy`, `WorkloadRecommendation`, `Namespace`, `ResourceQuota` and `Node` reads are served from an informer cache, which keeps of a Node only its name and capacity, and of a ResourceQuota its scopes and its status; only the owner chain reaches the apiserver, up to two Gets one after the other (the pod's ReplicaSet or Job, then its workload's own annotations), each bounded at 2s. So the governance decision's reads (Policies, owner resolution, the owner's and the Namespace's annotations) share 3s, and the `WorkloadRecommendation` read keeps a 1s reserve that a slow owner Get cannot eat into. A DaemonSet's pod is given the [variant of its node's size](recommendation-pipeline.md#variants) from a Node read within that same reserve; a node the cache does not hold costs the pod nothing but the variant, since it then gets the Recommendation over all nodes. Policies are listed without deep copies, and a Policy's label selector is compiled once per version of the Policy rather than on every admission.

**Stub writes (the webhook's only write).** The webhook computes nothing, so it never writes a recommendation. It does write one thing, the container snapshot of identities the controller cannot see. When a pod is admitted for a workload identity that has no `WorkloadRecommendation` at all, it creates an empty-status **stub** — recording the admitted pod's container set in `status.observedResources` — and admits the pod unchanged. Creating the object is what puts the identity into the controller's work-list; the [computation phase](#computation) fills in the recommendation on its next cycle, so the next pod of that workload is injected. For a departed identity, or one that never got a snapshot, it replaces the snapshot when the admitted pod's containers differ, so a short-lived identity is computed against its latest run rather than its first.

This is how identities no reconcile ever sees alive — bare pods and standalone Jobs created and deleted between two reconciles — get discovered. See [Cold start](workload-recommendations.md#cold-start-stub-recommendations) for the full lifecycle.

Every `WorkloadRecommendation` write, the controller's and the webhook's, goes through `internal/wlrcache`; so does every judgement on a stored object (what the webhook injects, what the sweep deletes) and every delete. See [Lifecycle](workload-recommendations.md#lifecycle).

## Dashboard (`k8s-sustain dashboard`)

The dashboard is an optional web UI that provides:

- **Policy overview** — list all policies with status, namespaces, workload types
- **Workload metrics** — interactive CPU and memory time-series charts
- **Policy simulator** — test "what-if" changes to a workload's governing policy (percentiles, headroom, min/max, limits, coordination), assembled and computed exactly as the controller does

It is read-only: it queries the Kubernetes API and Prometheus but never modifies any resources. See the [Dashboard guide](../guides/dashboard.md) for details.

## Recommend-only mode

See [Recommend-only mode](update-modes.md#recommend-only-mode).

## Recommendation pipeline

See [Recommendation Pipeline](recommendation-pipeline.md) for how recommendations are computed.

## Prometheus recording rules

k8s-sustain ships recording rules that the controller and dashboard query. See [Recording Rules](../reference/recording-rules.md) for the full catalogue.

## Policy selection

Each workload explicitly opts into one policy through the `k8s.sustain.io/policy` annotation; the controller, webhook, dashboard and OOM watcher decide which Policy governs it through the same module, `internal/governance`. See [resolution order](../reference/annotation.md#resolution-order).
