# Workload Recommendations (cache CRD)

`WorkloadRecommendation` (`kubectl get wlrec`) is a namespaced custom resource that caches the most recent recommendation the controller computed for one workload identity. The admission webhook never queries Prometheus, so this cache is its **only** source of recommendations at pod admission.

## Why it exists

Only the controller talks to Prometheus, on its reconcile cadence (`--reconcile-interval`, default 5m). The webhook has no Prometheus client, so without a shared cache it would have nothing to inject. Keeping the last-known-good value in the cluster API means:

- All webhook replicas see the same value, and add no Prometheus load.
- Webhook restarts don't lose the last computed recommendation.
- Operators can inspect what the webhook would inject with `kubectl get wlrec`.

## Lifecycle

The object's name is `<lowercase-kind>-<workload-name>` in the workload's namespace (names over 253 characters are truncated with a stable hash suffix). Every write to it, and every judgement on it, goes through one module (`internal/wlrcache`), so which component owns which field is decided in one place.

### Writers

| Writer | When | What it writes |
| --- | --- | --- |
| **Request** (webhook) | A pod is admitted for an identity with no object, or one the controller keeps no live view of | Creates an empty-status [stub](#cold-start-stub-recommendations) carrying the pod's containers in `status.observedResources`; refreshes that snapshot for a departed identity. Never touches a Recommendation |
| **Ensure** (controller, claim) | Every reconcile, for each live identity the Policy governs | Creates the object or adopts it (`spec.policy` and the `k8s.sustain.io/policy` label become the governing Policy's), replaces `status.observedResources` with the members' containers when it differs, clears `status.departed` and restamps `status.servableUntil` for a live identity |
| **Record** (controller, computation) | Every reconcile, once per identity on the work-list, and for each Conflicted identity the Policy is party to | One status write with the pass's decision: `status.outcome`, `status.departed`, for `Computed` the Recommendation (a resource without data [keeps what it held](#a-resource-without-data)), its `trace`, `observedAt` and `computedBy`, a DaemonSet's [`variants`](#schema), and [`servableUntil`](#how-long-a-recommendation-is-served). An unchanged decision costs no write |

Record is the only writer of the Recommendation and the only one that marks an identity departed, so a departed identity whose samples are still in its query window costs at most one status write per 10 minutes, the interval after which an unchanged Recommendation is rewritten only to refresh `observedAt`, and with it `servableUntil`. That keeps a stable workload's Recommendation served while etcd writes scale with change rather than workload count.

The controller applies an identity's Recommendation only once its Record has landed: an identity whose object could not be ensured or written is left alone that cycle and counted as failed, because the replacement pods of an eviction would read the old value at admission.

### States

| State | How it gets there | `status` |
| --- | --- | --- |
| Undecided | Request or Ensure created it; no pass has recorded anything yet | No `outcome`, no `containers` |
| No Recommendation yet | A pass recorded `NoData`, `TooYoung`, `FetchFailed` or `Conflicted` and none was ever computed | `outcome` set, no `containers` |
| Computed | A pass of the governing Policy computed a Recommendation | `outcome: Computed`, `containers`, `computedBy`, fresh `observedAt` and `servableUntil` |
| Kept | A later pass recorded another outcome | That outcome; the last `containers`, `computedBy`, `observedAt` and `servableUntil` kept |
| Departed | The identity has no live member left | `departed: true`, with whatever the last pass recorded |
| Conflicted | Its members are governed by different Policies | `outcome: Conflicted`; everything else frozen ([below](#conflicted-identities)) |
| Adopted | Another Policy now governs the identity | `spec.policy` names the new Policy; `computedBy` still names the old one until the new one computes |

### A resource without data

A pass computes each container's CPU and memory separately, and can have data for one and not the other: a finished Job's CPU samples leave the Policy's window a few minutes before its memory samples, a CronJob runs less often than its window, a container stops reporting one resource. "No data" means no signal justified a request for the resource: no usage sample in its window and, for memory, no OOM kill to anchor on.

When a pass computes an identity and has no data for a resource of a container the identity still declares, **that resource keeps the request and limit the object holds**. The outcome is still `Computed`, as long as one resource of one container was computed; when none was, it is `NoData` and the whole Recommendation is kept. So missing data never erases a stored value, whether it covers the whole identity, one container or one resource.

A retained resource is marked in the [trace](#schema): it keeps the stages of its last computation, followed by a `retained` stage whose `since` fact is the time of the first pass that retained it. A later pass that retains it again leaves `since` alone. When data returns, the resource is computed and the stage is gone. A resource starting or ceasing to be retained is written at once.

```yaml
status:
  outcome: Computed
  containers:
    app:
      cpuRequest: 55m               # kept: the pass had no CPU sample
      memoryRequest: 40Mi           # computed by the pass
  trace:
    app:
      cpu:
        request:
        - stage: percentile         # the stages of its last computation
          value: 49800u
        - stage: headroom
          value: 55m
        - stage: clamp
          value: 55m
        - stage: retained
          value: 55m
          facts:
            since: "2026-05-01T12:40:00Z"
      memory:
        request:
        - stage: percentile
          value: "35651584"
        - stage: headroom
          value: 40Mi
        - stage: clamp
          value: 40Mi
```

Nothing is retained for:

- a resource whose request the Policy keeps (`keepRequest`): it has no value, by the Policy's choice;
- a container the identity no longer declares, which leaves the Recommendation as before;
- values another Policy computed (`computedBy` differs from `spec.policy`), which are [withheld](#a-recommendation-is-served-only-to-its-policy) anyway;
- values past [`servableUntil`](#how-long-a-recommendation-is-served), which are no longer injected.

A retained resource has no time bound of its own: it lasts as long as the object's Recommendation is served. While another resource of the identity is still computed, each pass keeps `observedAt` and `servableUntil` moving, so the retained value stays until data returns. Once nothing is computed the outcome is `NoData` and the stamp stops moving. A DaemonSet's [variants](#schema) follow the same rule, each against its own stored values, as long as the variant has data for another resource. A variant with no data at all is not retained while the cluster has nodes of its size: it [loses its values](recommendation-pipeline.md#variants) and its pods get the Recommendation over all nodes.

Two things follow. A [Simulation](../guides/dashboard.md#policy-simulator) retains nothing: it shows what the settings compute now, so it has no value for a resource the stored Recommendation retains. And the stages that judge the pod as a whole, the [node fit](recommendation-pipeline.md#node-fit) and the rounding to [integer CPU](recommendation-pipeline.md#integer-cpu), count a retained resource at the request its container declares, or at its limit when it declares no request, not at the retained value.

### A Recommendation is served only to its Policy

The webhook injects a Recommendation only into pods whose resolved Policy both governs the object (`spec.policy`) and computed the values (`status.computedBy`). When another Policy adopts an identity, the previous Policy's values stay in the object but are withheld from every pod until the new Policy records a Recommendation of its own; until then pods start on their template resources, whatever the new Policy's first passes record (too young under its minimum age, no data under its window, a failed fetch).

An object written before `status.computedBy` existed carries none, and is withheld until its Policy records a Recommendation: a live identity with samples gets one on its next reconcile.

### How long a Recommendation is served

Every status write of the controller stamps `status.servableUntil`, the time the webhook stops injecting the Recommendation. The controller computes it from what the object holds, so it is always consistent with it:

- **A live identity**: `observedAt` plus the staleness budget, the larger of 30 minutes and three times `--reconcile-interval`.
- **A Departed or Conflicted identity**: its last computation plus `--recommendation-retention`, the same window the [sweep](#garbage-collection) keeps its object for.

Only a `Computed` outcome moves `observedAt`, so `NoData`, `TooYoung`, `FetchFailed` and `Conflicted` never extend the stamp. An object without one, written before the field existed, gets its first only from a `Computed` record: until then nothing is injected from it, whatever else the controller writes. A stable `Computed` Recommendation is rewritten every 10 minutes, so whatever the interval it stays served through a reconcile that runs one interval late:

| `--reconcile-interval` | Staleness budget |
| --- | --- |
| `1m` | `30m` |
| `5m` (default) | `30m` |
| `30m` | `1h30m` |
| `6h` | `18h` |

The webhook holds no freshness setting of its own: it serves a Recommendation only before the stamp. Because the stamp is an absolute time, a controller that stops reconciling stops injection once it passes. An object without a stamp is served nothing until the controller next records a decision for it.

### Garbage collection

Three independent mechanisms delete objects, each only at the revision it judged (its UID and `resourceVersion`), so an object rewritten since it was listed — adopted by another Policy, say — is judged again rather than deleted:

- **Per-cycle sweep** — at the end of each reconcile, deletes the objects naming the Policy whose identity no Policy governs any more (annotation removed, namespace excluded, kind disabled, selector narrowed), and the objects of Departed and Conflicted identities past the [retention window](#retention-for-ephemeral-workloads). It judges them against the inventory the reconcile read at its start, as of that instant: an object created after it, or in the 10 minutes before it, is never swept, however long the reconcile took, and one now governed by another Policy is left for that Policy to adopt.
- **Policy-deletion finalizer** — `k8s.sustain.io/cleanup` on every `Policy` blocks its deletion until every object still naming it is deleted. An object another Policy adopts while the cleanup runs (a GitOps rename creates the new Policy before deleting the old) survives: the delete conflicts, and the retry no longer lists it.
- **Orphan reaper** — every 10 minutes, deletes objects whose `spec.policy` names a Policy that no longer exists (e.g. after `kubectl delete policy --force --grace-period=0`, which skips finalizers).

Deleting a namespace deletes its recommendations.

## Cold start: stub recommendations

The controller's claim only creates objects for identities it sees alive. A Job that runs for ninety seconds, or a bare-pod group that is up only between two reconciles, may never be seen. Stubs get those identities into the cache:

1. **The webhook creates a stub.** On an admission with no `WorkloadRecommendation` for the identity, the webhook creates one with `spec.workloadRef`, `spec.policy`, the `k8s.sustain.io/policy` label, the `k8s.sustain.io/stub: "true"` label and an empty `status`, records the pod's per-container requests and limits in `status.observedResources`, and admits the pod unchanged. The write runs asynchronously, never blocks the admission, and is a `Create` (never an `Update`), so it cannot clobber a populated recommendation. The container snapshot lets computation work on an identity that has no workload object left to read a template from.

2. **Computation fills it in.** From then on the identity is in the controller's work-list and is recomputed every reconcile through the same pipeline as every other object. Admissions before that reconcile read the object as *undecided* and create nothing more.

3. **`NoData` and `TooYoung` are retried.** If the identity produces nothing — too young for the [workload-age gate](recommendation-pipeline.md#stages), or no usable samples yet — computation sets `status.outcome` to `TooYoung` or `NoData`. That is not terminal: the next reconcile recomputes it, so a new identity converges within one reconcile interval of Prometheus having enough history. Neither outcome overwrites an existing recommendation.

4. **Later runs add new containers to the snapshot.** While the identity is departed (or has no snapshot), an admitted pod running a container `status.observedResources` lacks adds it; entries the snapshot already holds are kept. An identity the controller never catches alive is still computed for every container its runs have used, and pods of one group that run different container sets cannot flip the snapshot back and forth. Once the identity is live again, the claim replaces the snapshot with its members' union, which drops containers no run uses any more.

Because retained objects are recomputed whether or not their workload is alive, a standalone Job or recurring bare-pod group converges even if no reconcile ever catches it running — as long as the object survives the gap between runs (see [retention](#retention-for-ephemeral-workloads)). An identity whose **name changes on every run** (timestamp or hash suffix) never accumulates history; give it a stable name, run it under a CronJob, or group runs with the [`k8s.sustain.io/owner-name` annotation](../guides/standalone-pods-and-grouping.md).

The first pod of a never-before-seen identity always starts on its template resources; the stub is for the *next* pod. To confirm cold start is converging, watch `k8s_sustain_webhook_recommendation_source_total` move from `missing` to `hit`. `kubectl get wlrec -l k8s.sustain.io/stub` lists identities first seen by the webhook.

## Schema

```yaml
apiVersion: k8s.sustain.io/v1alpha1
kind: WorkloadRecommendation
metadata:
  name: deployment-web              # <kind>-<name>
  namespace: example
  labels:
    k8s.sustain.io/policy: production-rightsizing
    # k8s.sustain.io/stub: "true"   # present when the webhook created the object
spec:
  policy: production-rightsizing    # the Policy that last governed the identity
  workloadRef:
    kind: Deployment
    namespace: example
    name: web
status:
  observedAt: 2026-05-01T12:34:56Z  # when containers was last computed
  servableUntil: 2026-05-01T13:04:56Z # the webhook injects containers until then:
                                    # observedAt + the staleness budget, or
                                    # + the retention window when departed or
                                    # Conflicted
  outcome: Computed                 # the last pass: Computed, NoData, TooYoung,
                                    # FetchFailed or Conflicted; unset = not decided yet.
                                    # Every outcome but Computed keeps containers
  computedBy: production-rightsizing # the Policy that computed containers; they are
                                    # injected only into that Policy's pods
  departed: false                   # true = retained for an identity with no live
                                    # member, served for the retention window
  containers:
    app:
      cpuRequest: 314m
      memoryRequest: 264Mi
      cpuLimit: 628m
      memoryLimit: 264Mi
      removeCpuLimit: false         # true when the policy says NoLimit
      removeMemoryLimit: false
  trace:                            # how each container's values were derived
    app:
      cpu:
        request:                    # the stages that ran, in order
        - stage: percentile         # usage percentile of the busiest pod
          value: 227500u
        - stage: headroom           # + headroom, rounded up
          value: 228m
        - stage: clamp              # after minAllowed/maxAllowed
          value: 228m
        - stage: coordination       # only when an autoscaler shapes it
          value: 314m               # re-clamped: the final request
          facts:
            overheadFactor: "1.375" # 110 / HPA target (80%)
        limit:
        - stage: requestsLimitsRatio
          value: 628m
          facts:
            ratio: "2"
      memory:
        request:
        - stage: percentile
          value: "183500800"
        - stage: oomFloor           # only after a recent OOM kill
          value: 240Mi
          facts:
            determined: "true"      # the floor set the final request
            anchor: killedAtLimit
            killedAtLimit: 200Mi
        - stage: headroom
          value: 264Mi
        - stage: clamp
          value: 264Mi
        - stage: coordination
          value: 264Mi
          facts:
            overheadFactor: "1"     # the HPA has no memory target
        limit:
        - stage: keepLimit          # the container's own limit...
          value: 200Mi
        - stage: guard              # ...raised to the request it fell below
          value: 264Mi
  variants:                         # a DaemonSet only: one Recommendation per node size
    8c-31Gi:                        # <cores>c-<GiB>Gi of the nodes' capacity
      since: 2026-04-28T09:12:00Z   # since when the DaemonSet has had data for the size
      lastSeen: 2026-05-01T12:30:00Z # when the cluster last had a node of the size
      containers:                   # as status.containers, from the pods on these nodes
        agent:
          cpuRequest: 60m
          memoryRequest: 96Mi
      trace:                        # as status.trace, for these values
        agent:
          cpu:
            request:
            - stage: percentile     # the busiest pod on nodes of this size
              value: 59500u
            - stage: headroom
              value: 60m
            - stage: clamp
              value: 60m
    64c-252Gi:                      # first seen under 4 hours ago: no values yet
      since: 2026-05-01T12:28:00Z
      lastSeen: 2026-05-01T12:30:00Z
  observedResources:                # what the workload actually ran with
    app:
      cpuRequest: "1"
      memoryRequest: 128Mi
      cpuLimit: "2"
      memoryLimit: 200Mi
    istio-proxy:
      init: true                    # init or sidecar container
      cpuRequest: 100m
      memoryRequest: 128Mi
```

`removeCpuLimit` / `removeMemoryLimit` carry the Policy's `NoLimit` intent, since a nil `cpuLimit`/`memoryLimit` alone cannot distinguish "leave alone" from "remove".

`computedBy` is written with every `Computed` outcome and kept by every other one, like `containers`. It differs from `spec.policy` only after another Policy adopted the identity and before that Policy computed a Recommendation of its own; the webhook then withholds `containers` from every pod (see [above](#a-recommendation-is-served-only-to-its-policy)).

`trace` is the record of how each container's values were derived: per resource, the list of [stages](recommendation-pipeline.md#stages) that ran on the request, in order, then those that ran on the limit (the strategy, any limit-side signal, the LimitRange bound, the guard). Each entry has a `stage` name, its `value` (or `removed: true` for a stripped limit; neither on a limit stage means the container has no limit) and the stage's own `facts`; the [Trace](recommendation-pipeline.md#trace) section lists them. A stage that did not run is absent: `surge` without a level read over the hold, or for a resource the autoscaler scales on, `oomFloor` without a recent OOM kill, `capped` for a container that was not [capped](recommendation-pipeline.md#capped) at its limit in the last 24 h, or on the side the limit strategy leaves it none, `coordination` without autoscaler coordination, `percentile` for memory anchored on an OOM kill alone, `nodeFit` when the pod already fits the largest node, `limitRange` when the namespace's LimitRanges moved nothing, `integerCPU` unless the Policy keeps integer CPU and the request of a container declaring it was not an integer, `guard` when the limit was not below the request, `retained` unless the last pass had [no data for the resource](#a-resource-without-data) and kept its value; a resource whose request is kept has no trace. `percentile` and `surge` are stored at full precision (nanocores, bytes). The `oomFloor` stage's `determined` fact says the floor set the final request: it beat the percentile and the surge, and no clamp, before or after coordination, node fit or LimitRange replaced it. The trace is written together with `containers`; a pass whose values are unchanged but whose trace moved (a percentile that rounds to the same request) writes nothing, so the trace can lag the latest samples by up to the 10-minute refresh. The `retained` stage does not lag: a resource starting or ceasing to be retained is written by the pass that finds it.

`variants` holds, for a DaemonSet whose Policy [sizes it per node size](recommendation-pipeline.md#variants), one entry per node size the DaemonSet has had data for; no other identity has any. `containers` and `trace` above stay the Recommendation over all its nodes. A pod on a node of a size whose entry holds `containers` is injected and resized with that entry's, and with the value over all nodes for a container the entry does not name and for a resource it holds no value for, request and limit together; a pod on any other node, or whose node's size is not known for certain, with the value over all nodes (see [which one a pod gets](recommendation-pipeline.md#variants)). An entry is served only where `containers` above is: to pods of `computedBy`'s Policy, before `servableUntil`. An entry's `since` is when the DaemonSet began to have data for the size, and does not move while it has: the entry gets no `containers` until the size has been seen for 4 hours, or for the Policy's window when that is shorter (the longer of its CPU and memory windows, and never less than 10 minutes), unless an OOM kill on a node of that size excuses it. A `Computed` pass without data for the size unsets `since`, and removes the entry's `containers` and `trace` when the cluster has a node of the size; the entry stays. The pass that finds data again sets `since` anew, so the size waits to be trusted as a new one does. `lastSeen` is when the cluster last had a node of the size, rewritten at most every 10 minutes; the entry is removed once that is longer ago than `--recommendation-retention`, and created only while the cluster has a node of the size. An entry's `containers` are written by a `Computed` outcome only, with their `trace`, and are `computedBy`'s like the rest: after another Policy adopts the identity and computes, an entry it did not compute holds none. A trace moving alone, or `lastSeen` under 10 minutes old, costs no write. `outcome`, `observedAt` and `servableUntil` are the object's, not an entry's. A Policy set to `daemonSetSizing: AllNodes` removes them all at its next pass.

`observedResources` is written by the controller's claim from the union of the identity's governed members' containers (or by the webhook from the admitted pod, for an identity the controller sees no live member of). It keeps current-vs-recommended visible on the dashboard after the workload is gone, and supplies the container list for identities with no workload object.

`kubectl get wlrec` shows `outcome` as a column next to the policy.

| `status.outcome` | Meaning | `containers` |
| --- | --- | --- |
| `Computed` | A Recommendation was computed on the last pass, for one resource of one container at least | Fresh, with its `trace` and `computedBy`; a resource the pass had no data for [keeps its value](#a-resource-without-data) |
| `NoData` | Prometheus answered with nothing recommendable | Last Recommendation kept, if any |
| `TooYoung` | The identity is younger than the [minimum age](recommendation-pipeline.md#stages) | Last Recommendation kept, if any |
| `FetchFailed` | The identity's inputs could not be read; retried with backoff | Last Recommendation kept, if any |
| `Conflicted` | Its members opt into different Policies; nothing is recomputed | Frozen |

## Conflicted identities

An identity is **Conflicted** when its members are governed by different Policies — `api-blue` opting into `p` and `api-green` into `q`, both grouped as `Deployment/api`, or two bare pods sharing an owner-name. A member that opts out, or whose Policy does not accept it (missing, kind not managed, selector not matching), is no party to a conflict.

No Policy governs a Conflicted identity until its members agree again:

- The controller does not rewrite its `WorkloadRecommendation`'s `spec.policy` or label, does not recompute it and applies nothing to its pods. It only records `status.outcome: Conflicted` (and, since its members are live, clears `status.departed`).
- The stored Recommendation stays frozen, served like a departed one's for the retention window past its last computation, and kept by the sweep for that window. The webhook injects it only into pods of the Policy that computed it (counted as `retained`); pods of the other Policy are admitted unchanged (counted as `other-policy`).
- When the conflict resolves, the Policy that governs again adopts the object. If that is the other Policy, the frozen values were never computed for its pods and stay withheld until it computes its own.
- It counts towards neither Policy's `k8s_sustain_policy_workload_count`, and loses the controller's health series (pods, stale pods, retry state). The dashboard lists it once, in the Conflicted state, under no Policy.
- The controller logs every reconcile of a party Policy until the conflict is resolved. Fix it by aligning the members' policy annotations or giving them distinct `k8s.sustain.io/owner-name` values.

## Retention for ephemeral workloads

By default a `WorkloadRecommendation` is deleted as soon as no Policy governs its identity. Ephemeral workloads need a different rule, so the sweep distinguishes two cases:

- **The identity is Departed** — no live member left: the objects were deleted (bare pods, TTL- or hook-deleted Job) or the only one is a Job in a terminal state. The recommendation is kept, and served, for the retention window (`--recommendation-retention` / Helm `controller.recommendationRetention`, default `168h`, greater than zero) past its last computation. The dashboard shows it as a *Departed* identity. A Conflicted identity's frozen recommendation is kept for the same window.
- **The identity still has live members but opted out** (annotation removed, policy no longer matching, namespace excluded) — it is swept on the next reconcile regardless of retention. Objects created after that reconcile read its inventory, or in the 10 minutes before, are never swept.

**Retention decides whether recurring ephemeral workloads are sized at admission.** If the object is deleted between two runs, the next run cold-starts on template resources. Retention must exceed the longest gap between runs of the same identity: the `168h` default covers a weekly job; a monthly job needs more.

**The clock starts late.** A retained identity keeps being recomputed, and `observedAt` keeps advancing, while its samples are still inside the query window. Retention only starts counting once they age out, so a departed recommendation lives roughly **`window + retention`** — about 14 days with a `168h` window and the default retention. Budget object count and webhook memory against that figure.

**Retained recommendations are served for the retention window.** Each reconcile records a departed identity's decision with `status.departed: true`, which stamps `servableUntil` at its last computation plus the retention window, rather than the staleness budget. The webhook serves it — counted as `retained` rather than `hit` — until then; after that it counts as `stale`. The flag is cleared, and the stamp brought back to the staleness budget, as soon as the identity has a live member again; it is only set by a reconcile whose inventory read succeeded, so a workload the controller is merely failing to refresh still goes stale.

**Cost depends on whether the identity's name is stable.** The webhook's informer caches every retained object:

| Identity | Objects retained | Effect of raising retention |
| --- | --- | --- |
| CronJob-owned Jobs | One per CronJob | None — bounded |
| Bare pods, or standalone Jobs, carrying `k8s.sustain.io/owner-name` | One per annotation value | None — bounded |
| Standalone Jobs **without** that annotation | One per *run* (the Job's generated name) | Grows as runs-per-day × retention-days |

Annotate recurring Jobs with [`k8s.sustain.io/owner-name`](../guides/standalone-pods-and-grouping.md) before raising retention much past the default.

## Admission behaviour

The webhook makes no Prometheus calls, so every admission follows the same rule: it reads the identity's object and takes one **verdict** on it, from the object, the pod's resolved Policy and the current time alone. Each verdict increments `k8s_sustain_webhook_recommendation_source_total{source}`, the only place it is visible that a pod started on template resources:

| Verdict | `source` | When | Effect |
| --- | --- | --- | --- |
| Fresh | `hit` | Computed by the pod's Policy, before its `servableUntil` | Injected |
| Retained | `retained` | Computed by the pod's Policy for a departed or Conflicted identity, before its `servableUntil` | Injected |
| Withheld | `other-policy` | The object (`spec.policy`) or its values (`status.computedBy`) belong to another Policy: the other side of a [Conflicted identity](#conflicted-identities), or an identity [moving between Policies](#a-recommendation-is-served-only-to-its-policy) until the new one computes | Admitted unchanged |
| Stale | `stale` | Past its [`servableUntil`](#how-long-a-recommendation-is-served), or none stamped. The controller has fallen behind (stuck reconcile, backlog, or Prometheus unreachable from the controller) | Admitted unchanged |
| Absent | `missing` | No object | Admitted unchanged; a stub is created. Expected once per new identity; a sustained rate for one identity means the controller never computes it |
| Undecided | `undecided` | The object exists but no pass has recorded anything yet | Admitted unchanged; no stub |
| No data | `nodata` | A pass recorded an outcome, but there is no Recommendation yet. Checked before staleness | Admitted unchanged |

A Recommendation served by its verdict is still not injected into a pod the namespace's ResourceQuotas would then refuse: the pod is admitted on the resources its template declares, and the webhook logs the reason `over-quota` with the quota's name. See [Changes the quota has no room for](update-modes.md#changes-the-quota-has-no-room-for).

A read that fails (apiserver, RBAC or cache problem) counts as `error` and admits the pod unchanged.

The webhook never sees pods in the release namespace, `kube-system`, `kube-public`, or any namespace in the Helm value `excludedNamespaces`: the `MutatingWebhookConfiguration`'s `namespaceSelector` excludes them, so no annotation there has any effect at admission.

## Observability

- `kubectl get wlrec -A` lists every cached recommendation.
- `kubectl describe wlrec deployment-web -n example` shows the full status for one workload.
- `status.observedAt` shows when the data the webhook would serve was computed, `status.servableUntil` until when it serves it, and `status.computedBy` which Policy's pods it is served to.
- `status.trace` shows why a container has the values it has; the dashboard's workload detail page renders it as a table.

## RBAC

The controller and webhook share a ServiceAccount with cluster-wide access to `workloadrecommendations`; the dashboard has read-only access. See [Runtime security](../security.md#runtime-security).

Every k8s-sustain controller reconciles every `Policy` in the cluster, so install a single release per cluster.
