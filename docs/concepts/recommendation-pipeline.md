# Recommendation Pipeline

This page describes how k8s-sustain produces a per-container recommendation, from raw Prometheus metrics to the final request and limit values applied to a pod.

## Containers covered

Both regular containers and init containers are recommended by default.
Sidecar (restartable) and classic (one-shot) init containers are treated
uniformly: each gets a per-container recommendation derived from its own
Prometheus series. Set `spec.rightSizing.excludeInitContainers: true` on a
policy to skip init containers for the workloads it targets.

The controller recycles a running pod when a regular container or a
restartable sidecar drifts from the recommendation. Drift in classic init
containers does not trigger recycle — they have already exited; the new
requests apply on next pod creation via webhook injection.

## How the data is fetched

Before running the stages below, the controller fetches every identity's Prometheus inputs for a policy in **one batched call per policy**, not one query set per workload. A policy matching 2,000 workloads issues a handful of queries rather than several thousand.

The batch covers the policy's whole work-list, including identities with no live workload object — see [Computation](architecture.md#computation).

Every query of the batch is evaluated as of one instant: the pass reads its clock once, before the fetch, and computes every identity as of that same instant, so a fetch that takes minutes cannot mix inputs from different moments.

Each [signal](#signals) is read one after the other, its identities split into shards of one query each. Shards are sized by a projected sample budget — containers × the signal's samples per container, summed across the workloads packed into a shard — capped by `--query-shard-max-samples` (default `10,000,000`). The CPU and memory usage queries load one sample per minute of their window, the [surge](#surge) queries one per minute of their hold (and a resource whose `surgeHold` is `"0"` is not queried); the OOM query reads three 24h rules as an instant vector, one sample per rule, so its shards are bounded by the 1,000-workload cap on a shard instead. The cap exists because Prometheus's own `--query.max-samples` (default `50,000,000`) *rejects* an over-budget query outright, which would fail every workload sharing that shard rather than just the excess ones; the default leaves a 5× margin. Independently, `--prometheus-max-inflight` (default 8) caps concurrent queries across the whole controller process so k8s-sustain cannot saturate a Prometheus shared with dashboards and alerting.

A shard query that fails is retried once. If it fails again, its identities are re-queried one shard each, with the same query narrowed to one name, so a shard Prometheus rejects as a whole does not cost its healthy members their inputs — a single identity is just a batch of one. An identity whose usage or surge query still fails on its own has failed its fetch: each of its workloads is retried with backoff (see [Application](architecture.md#application)). The OOM signal is best-effort: when it cannot be read, the identity is computed without an OOM floor.

Every kind batches identically, including `Job` and `Pod`; a DaemonSet sized per node size is read through the per-size rules as well, in shards of its kind's own (see [DaemonSets and node sizes](#variants)). An identity whose container count is unknown (no observed-resources snapshot to size it by) gets a shard of its own; a departed identity with no snapshot at all is skipped, since there is no container set to compute against. An identity whose every workload is in retry backoff is not fetched.

The dashboard's simulations read their inputs the same way, one workload or a whole policy per call, and read a Simulation's [history](#history) through the same queries run over a range.

Coverage and health are observed separately and must not be derived from one another — see [Batch fetch coverage vs. failures](../reference/metrics.md#batch-fetch-coverage-vs-failures).

## Signals

A signal is an observed input that contributes one stage to a recommendation. Each one is a module of `internal/recommender` that owns everything about its input — the Policy settings it reads, its query and what that query needs from Prometheus (its [contract](../reference/recording-rules.md#signal-contracts)), how it is parsed, what a shard of it costs, whether an identity can be recommended without it, whether it excuses an identity's age, its stage and its trace stage:

| Signal | Role | Resource | If it cannot be read | Trace stage |
|--------|------|----------|----------------------|-------------|
| CPU usage | base: sets the request | CPU | the identity's fetch fails | `percentile` |
| Memory usage | base: sets the request | memory | the identity's fetch fails | `percentile` |
| CPU surge | base: sets the request | CPU | the identity's fetch fails | `surge` |
| Memory surge | base: sets the request | memory | the identity's fetch fails | `surge` |
| OOM floor | adjuster: can only raise the request | memory | computed without the floor | `oomFloor` |
| CPU capped | adjuster, or limit adjuster: by the limit strategy | CPU | computed without it | `capped` |
| Memory capped | adjuster, or limit adjuster: by the limit strategy | memory | computed without it | `capped` |

A signal's stage sits on the request side (base or adjuster) or on the limit side (limit adjuster: can only raise the limit the strategy set). The [capped](#capped) signals hold a stage on each side and run on the one the Policy's limit strategy leaves them, since a limit derived from the request cannot be raised alone; they are fetched once either way. Base signals combine by max: when several contribute to one resource, the highest contribution sets the request, a tie going to the first in their fixed order, and the trace marks it as the determining stage. An adjuster only replaces the value the base signals set when it is higher. Each resource has two base signals, its usage then its [surge](#surge), so a surge equal to the percentile leaves the percentile as the determining stage. A surge justifies no request on its own: a resource with no usage percentile is one the pass has no data for, whatever its surge reads.

Every stage of a signal works from the same context: the resource's Policy settings, the container as the identity declares it (the union of its members' containers, with the requests and limits they declare, not a live pod's), completed with the defaults of its namespace's [LimitRanges](#limitranges), the instant the computation runs as of, the `averageUtilization` target the identity's autoscaler has on the resource, and, on the limit side, the final request. An adjuster is also given the value it starts from: on the request side what the base signals set, on the limit side the limit the strategy set, and nothing where there is none.

Every resource goes through the same fixed chain. Request side: base signals, adjusters, headroom, the min/max clamp, autoscaler coordination, the fit to the largest node the pod can land on, the namespace's LimitRanges, then, for CPU under a Policy that asks for it, the rounding to integer CPU. Limit side: the Policy's limit strategy applied to the final request, limit adjusters, the namespace's LimitRanges, then the guard. The order is not configurable.

The chain runs in passes over the identity's containers: the request side of every container up to coordination, the node fit, which judges the pod as a whole, the LimitRange bound on every request, the rounding to integer CPU, which judges the pod again, then every container's limit side, so each limit derives from the final request.

## Stages

The recommender runs each container through the following stages, in order:

1. **Workload-age gate.** An identity younger than 10 minutes is skipped (`k8s_sustain_recommendation_skipped_total{reason="workload_too_young"}`, log `skipping recommendation: workload too young`), so a percentile over a workload's first few one-minute points, the first of which can read low while its containers start, is never injected.
    - Age is the *earliest* of the identity's members' `creationTimestamp`s and its `WorkloadRecommendation`'s, which records when k8s-sustain first saw the identity. A new member of an owner-name group, or a new pod of a bare-pod group, does not reset it.
    - The `WorkloadRecommendation` is what lets ephemeral kinds pass: a standalone Job is re-created each run and a bare pod lives for one run, but their cache object persists across runs.
    - All kinds are gated, bare pods included. The controller and the dashboard's simulations date the identity the same way.
    - The gate asks every signal whether its values excuse the identity's age. Only the OOM floor does: a recent OOM in any container of the workload (in the Prometheus 24h window, or seen by the live [OOM watcher](architecture.md#pod-oom-watcher) in the last 30 minutes) bypasses the gate so a crash-looping container still gets a memory recommendation. The OOM floor decides what counts as recent, once, for both the gate and the floor.
    - Age is measured against one instant per reconcile pass, taken once the pass's Prometheus fetch has returned, from the clock the live OOM watcher's 30 minutes are measured against.
    - Losing Prometheus data (retention loss, reinstall) while the cache object survives lets an identity pass on only minutes of samples.
2. **Keep request.** When `requests.keepRequest: true` is set for a resource, its request and limit are left unchanged and the remaining stages are skipped for that resource.
3. **Query.** Read the percentile-of-usage from a recording rule over the configured window (`spec.rightSizing.resourcesConfigs.<cpu|memory>.window`). The signal is a genuine per-pod percentile: `quantile_over_time(p, …[window])` over the `k8s_sustain:workload_max_pod_<cpu|memory>` recording rule, which at each instant is the **busiest replica** (`max by` across pods, per container). The query reads that rule as a plain range vector at the rule's own 1m evaluation interval; raising that interval to cut Prometheus load would coarsen every recommendation percentile. Collapsing across pods in the recording rule (rather than at query time) keeps this scan cheap — one series per workload×container — and immune to pod-name churn, since dead pods drop out of the `max`. Because the percentile already covers the hottest replica, there is **no replica division and no separate per-pod floor**.
4. **Surge.** Read the level the busiest replica has held, over the resource's `surgeHold` — see [Surge](#surge). The higher of the percentile and the surge goes on to the next stages, the percentile on a tie. A resource the workload's autoscaler targets on `averageUtilization` has no surge, nor one whose `surgeHold` is `"0"`.
5. **OOM floor (memory only, per container).** When THIS container OOM'd in the last 24 h (`k8s_sustain:workload_oom_24h` keeps the `container` label, so the recency check is per-container, and counts each [kill](../reference/recording-rules.md#k8s_sustaincontainer_oom_kills) once, for 24 h after it happened), its memory recommendation is floored at `max(peak_working_set_24h, oom_time_limit × 1.20)` before headroom. The floor never applies to innocent siblings: if container A OOMs, a sidecar B in the same pod keeps its pure percentile recommendation — even though the (non-OOM-scoped) peak rule reports a 24h high-water mark for B — and B gets no memory recommendation via the OOM bypass if it has no usage data. Two anchors are combined so the floor degrades gracefully: the peak working-set is precise when cAdvisor observes it, while the OOM-time limit bump is the safety net when peak is unreliable (cgroup v2 / sub-scrape OOM kills can hide the real high-water). The bump factor (`1.20`, matching VPA's `MemoryBumpUpRatio`) lifts the recommendation above the limit the kernel killed at, breaking the OOM loop. The OOM-time limit is the last limit the killed container instance ran at ([`container_oom_kill_limit:bytes`](../reference/recording-rules.md#k8s_sustaincontainer_oom_kill_limitbytes)), so neither k8s-sustain's response to the kill nor a limit from before a raise that preceded it is taken for it. It only refreshes when a new OOM kill is recorded, so once the workload fits after a bump, the recorded limit stays at its pre-bump value and stops growing. The metric `k8s_sustain_oom_floor_applied_total{container}` increments when the floor determined the final request: it beat the percentile and the surge, and no min/max clamp, before or after coordination, node fit or LimitRange replaced the value (the `determined` fact of the trace's `oomFloor` stage).

    The floor also fires when the in-memory [Pod OOM watcher](architecture.md#pod-oom-watcher) saw this container killed in the last 30 minutes, before the recording rule surfaces it; that kill also bypasses the age gate. The controller's inputs fetcher merges the watcher's kills into each identity's OOM inputs as of the pass's instant (a kill after it waits for the next pass), so the floor treats both sources alike; the dashboard's simulations have no watcher and see the Prometheus kills only. Its anchor is the memory limit the kubelet had actually applied at the kill (`ContainerStatus.Resources`), combined with the Prometheus anchor by `max()`: Prometheus survives a controller restart but records a kill's limit minutes after the kill, while the live record is immediate but in-memory only. Reading the *applied* limit rather than the spec keeps the anchor from compounding on the pipeline's own previous output.
6. **Capped, where the limit follows the request.** When the container was [capped](#capped) at its limit in the last 24 h and the Policy's limit strategy derives the limit from the request, the request is floored at 1.2 times that limit divided by the strategy's ratio, and at most at twice what steps 3 and 4 set, so the derived limit ends above the limit the container was capped at. The higher of this and the OOM floor goes on. A limit the container keeps is raised at step 14 instead, and the request left alone. A resource the workload's autoscaler targets on `averageUtilization` gets none here, nor one whose `limits.whenCapped` is `Ignore`.
7. **Headroom.** Multiply by `(1 + headroom/100)` to add a safety buffer.
8. **Clamp.** Floor to `minAllowed`, cap at `maxAllowed` (when set). `maxAllowed` always wins, including over the OOM floor.
9. **Autoscaler coordination.** When `autoscalerCoordination.enabled` and the workload is targeted by an HPA or KEDA `ScaledObject`:
    - **Overhead.** Multiply by `(100 / hpa_target_pct) × 1.10`, or by 1 for a resource the autoscaler has no `averageUtilization` target on.
    - **Replica-budget correction (CPU only).** When `autoscalerCoordination.replicaBudgetAnchor` is set, multiply the CPU request by `clamp(current_replicas / target_replicas, 0.5, 2.0)`, where `target_replicas = round(min + anchor × (max - min))` — see [Autoscaler Coordination](autoscaler-coordination.md#replica-budget-correction-opt-in).
    - **Clamp again.** The clamps from step 8 are re-applied so explicit policy caps survive coordination.
10. **Node fit.** Unless the Policy sets `nodeFit: Disabled`, the pod's requests are kept within what the largest node the pod can land on holds — see [Node fit](#node-fit). A DaemonSet is never fitted this way: each of its [variants](#variants) is fitted to the nodes of its own size.
11. **LimitRange, on the request.** The request is raised to the `min` and capped at the `max` of the namespace's LimitRanges, and raised to meet a kept limit their ratio applies to — see [LimitRanges](#limitranges). This bound wins over every stage before it.
12. **Integer CPU (CPU only).** Under a Policy that sets `keepIntegerCPU: true`, the CPU request of a container declaring integer CPU is rounded to an integer CPU, within every bound above — see [Integer CPU](#integer-cpu).
13. **Limit strategy.** Apply the `limits` strategy to the final request: `equalsToRequest`, `requestsLimitsRatio` (request × ratio) and `keepLimitRequestRatio` (request × the container's current limit-to-request ratio) derive a limit; `noLimit` removes it; `keepLimit`, the default, keeps the container's own limit. `keepLimitRequestRatio` keeps the container's limit when it has no request or no limit to take a ratio from.
14. **Limit adjusters.** Each limit-side signal may raise the limit, never remove it or give one to a container without. One runs here, [capped](#capped): a limit the container keeps and was capped at in the last 24 h is raised to 1.2 times that limit, at most twice the limit the container declares.
15. **LimitRange, on the limit.** The limit is kept within the `max` and the ratio of the namespace's LimitRanges, and a limit the Policy removes is set where the namespace would hand a default one back — see [LimitRanges](#limitranges).
16. **Guard.** When a limit results, derived or kept, and it is below the final request, it is raised to the request: the apiserver rejects a pod whose limit is below its request, and the request may carry the OOM floor, so the limit gives way, never the request. In practice this concerns kept limits (`keepLimit` or no strategy, and `keepLimitRequestRatio` without a ratio): the OOM floor, headroom, `minAllowed` or coordination can each push a request above the limit the container runs. A removed limit needs no guard. The guard breaks no LimitRange: the request is within the namespace's `max`, and a limit equal to its request passes every ratio.

Every stage that runs is recorded in the identity's `WorkloadRecommendation` as the [trace](#trace).

## Surge

A percentile over a long window follows a rise slowly. With the defaults, p95 over 168h moves only once the new level fills 5% of the window: 8.4 hours during which the pods use more than the request the scheduler placed them by. The surge is each resource's second base signal: it reads the level the busiest replica has held, and the request follows it at the next pass.

**What it reads.** A level held, not a spike and not a pod's start:

- **CPU**: the level the busiest replica was at or above for 9 of the last 11 minutes, among the pods past their first 10 minutes ([`k8s_sustain:workload_held_pod_cpu:cores`](../reference/recording-rules.md#k8s_sustainworkload_held_pod_cpucores)). A spike of up to 8 minutes (a cron, a cache warm-up, a collection burst) does not raise it, and up to 2 minutes of dip or of missing samples do not lower it. A pod's first minutes are start-up work, not load: counted, every rollout would read as a rise.
- **Memory**: the busiest replica's working set, the rule the percentile reads, start included. A working set is a level already, and one a container reaches at its start is one it needs.

**The hold.** The signal's value is the highest reading of the last `surgeHold`, `24h` by default: `max_over_time(<rule>[hold])`.

- A level read once stays in the request for the hold. When the hold has passed the contribution ends in one step, and the decrease goes through the [downsize threshold](../reference/policy.md#downsize-threshold) like any other.
- Nothing is stored and nothing decays: the value is read from Prometheus at each pass, so a Simulation and its [history](#history) compute the same surge.
- A hold longer than the resource's `window` is read as the window: a request is never sized from further back than its window.
- `surgeHold: "0"` turns the signal off for the resource.

**How long a rise takes to count.**

| The rise | Read after |
|---|---|
| CPU, on pods already running | 9 minutes, whatever the hold |
| CPU, with a rollout | about 19 minutes after a new pod's container starts. A rollout that replaces every pod within 10 minutes leaves nothing to read until then; what the hold already holds still counts |
| CPU, on pods that live under 10 minutes (short Jobs) | never: they keep the percentile alone |
| Memory | the next minute |

Then comes the pass. Where pods are resized in place, the [surge watcher](architecture.md#surge-watcher) starts it within about a minute for a container whose level is more than 20% above the request its pods run with; otherwise it is the regular one, `--reconcile-interval` later at most (5m by default). A container restarted inside its pod, and a pod replaced under the same name (a StatefulSet's), are not told from a pod that kept running: their start-up CPU counts if it lasts 9 minutes.

**What it changes.** The higher of the percentile and the surge sets the request, before the OOM floor, headroom and every later stage, so a request a surge set still gets its headroom and stays within `maxAllowed`, the node fit and the namespace's LimitRanges. The [node fit](#node-fit) never trims a request below it.

- A daily CPU peak of 9 minutes or more stays reserved all day. p95 over 7 days leaves 72 minutes a day above the request; the level held in the last 24 hours leaves none. A shorter daily spike reserves nothing.
- A memory request is never below the highest working set the busiest replica reached in the last `surgeHold`, whatever its percentile.
- A one-off rise is released one hold later, in one step.
- On a cluster without in-place resize, following a rise means evicting pods, under the [usual safeguards](architecture.md#application).

**Autoscaled resources get none.** A resource the identity's autoscaler targets on `averageUtilization` has no surge, whether or not the Policy coordinates with the autoscaler — see [Autoscaler Coordination](autoscaler-coordination.md#surge). Its other resource still has one.

**DaemonSets.** Each [variant](#variants) reads the surge of its own node size, through the per-size form of the same rule.

## Capped

A container held at its limit cannot use more. Its usage stops rising there, so neither the percentile nor the surge reads what it needs: CPU is throttled, and memory is killed, which is when the OOM floor first reacts. With no headroom, a request rises to the limit and stays there. The capped signals read the cap itself, from usage against the limit, and raise the limit.

**What capped means.** A container whose usage is at its limit:

- **CPU**: its one-minute rate is at 95% or more of the limit its pod declares, in 4 of the last 5 minutes ([`k8s_sustain:container_cpu_capped_limit:cores`](../reference/recording-rules.md#k8s_sustaincontainer_cpu_capped_limitcores)). A container held by its CPU quota reads within a few percent of it. Four minutes of five is sooner than the 9 of 11 the [surge](#surge) asks of a level, on purpose: a container at its limit is already slowed.
- **Memory**: its working set is at 90% or more of the limit applied to it, at once ([`k8s_sustain:container_memory_capped_limit:bytes`](../reference/recording-rules.md#k8s_sustaincontainer_memory_capped_limitbytes)). What is left is the margin before a kill.
- **Throttling is not read.** A container that runs more threads than its limit has cores is throttled far below its limit, and a higher limit does not end that. It is not capped, and is left alone.
- **A container without a limit is never capped.**

**The target.** Each signal reads the highest limit the container was capped at in the last 24 h, and asks for a limit of at least 1.2 times it, the factor of the OOM floor.

**How the limit gets there** depends on the Policy's [limit strategy](../reference/policy.md#cpulimits-memorylimits), because a limit derived from the request cannot move alone:

| Limit strategy | What the stage does |
|---|---|
| `keepLimit`, which is the default, and `keepLimitRequestRatio` for a container with no ratio to keep | Raises the limit. The request is left to usage |
| `equalsToRequest`, `requestsLimitsRatio`, `keepLimitRequestRatio` | Raises the request to the target divided by the strategy's ratio, before headroom, so the derived limit reaches the target and a Guaranteed pod stays Guaranteed |
| `noLimit` | Nothing: the container has no limit to raise |

**At most doubled.** The stage never contributes more than twice what it starts from, and the trace records `bounded: ceiling` when that held it. A workload that uses whatever it is given, a busy loop or a runtime that sizes its heap to the limit, is capped at any limit, and without a ceiling each raise would call for the next.

- **A kept limit** starts from the limit the container declares. A limit of 1 CPU rises to 1200m, then, if the container is capped there too, to 1440m, 1728m and 2, where it stops. Past that only the [guard](#stages) lifts it, when the request itself lands above it: a container that fills its limit reads a fraction of a millicore over it, so the limit can gain a millicore at a time.
- **A derived limit** starts from what the percentile and the surge set. As usage rises into a raised limit those rise with it, and the stage starts from there: the double is no fixed stop, and a container that fills any limit is raised again at each step. What bounds it is [`maxAllowed`](../reference/policy.md#cpurequests-memoryrequests), the [node fit](#node-fit) and the namespace's [LimitRanges](#limitranges). Set `maxAllowed` on a resource whose containers use whatever they are given.

**A day.** A limit is recorded only while the container is capped at it, so the raise ends 24 h after the last time it was. A container capped again is raised again. Once a raise of a kept limit has ended, the Recommendation sets no limit: running pods keep the one they have, and new pods get the one their template declares.

**Memory and the OOM floor.** Both raise, and the higher wins: under a derived limit both floor the request, and under a kept limit the [guard](#stages) lifts the raised limit to a request the OOM floor set above it. A working set that climbs slowly past 90% of its limit is raised before a kill. One that jumps to its limit between two readings is killed first, and the OOM floor answers it.

**What the stage leaves alone.**

- **A request with no usage behind it.** A cap justifies no request on its own, and does not excuse a [Too young](#stages) identity. If the signal cannot be read, the identity is computed without it.
- **The node fit's floor.** A raise is what the container may need, not what it was seen to use: a request raised for a cap is still fitted to the largest node the pod can land on, down to what its signals read and no further.
- **An autoscaled resource's request.** On a resource the identity's autoscaler targets on `averageUtilization`, the request is not raised, for the reason it gets no surge. A limit the container keeps is still raised.
- **A kept request.** A resource whose `keepRequest` is set is not sized at all, its limit included.
- **A Policy that says so.** `limits.whenCapped: Ignore` turns the signal off for the resource.

The raised limit stays within the namespace's LimitRanges, like any limit.

**The pass.** Where pods are resized in place, the [surge watcher](architecture.md#surge-watcher) starts the pass within about a minute for a container that is capped at the limit its pods run with. Otherwise it is the regular one. A raise of a kept limit alone [never evicts a pod](../reference/policy.md#cpulimits-memorylimits): it is resized in place, or waits for the pod's replacement.

**DaemonSets.** Each [variant](#variants) reads the limits its pods were capped at on nodes of its own size, through the per-size form of the same rule.

## Node fit

A request larger than any node its pod can land on leaves every new pod of the identity Pending. Headroom on a container that already uses most of a node, the coordination factors, or the sum of a pod's containers can each produce one. The node fit runs after coordination and judges the pod as a whole.

**The candidate nodes.** A pod is fitted to the nodes it can land on. A node is a candidate when all of these hold:

- it is `Ready`, and has been for 10 minutes, and it is not cordoned;
- its labels satisfy the pod's `nodeSelector` and its `requiredDuringSchedulingIgnoredDuringExecution` node affinity, `matchExpressions` and `matchFields` alike, where one matching term is enough, as for the scheduler;
- the pod tolerates every `NoSchedule` and `NoExecute` taint the node carries. A `PreferNoSchedule` taint keeps no pod away and is ignored;
- it has left what the pod requests of every resource besides CPU and memory: an extended resource such as a GPU, huge pages, ephemeral storage. The pod's request is summed as the scheduler sums it (a container that declares only a limit requests its limit), and the node has left its `allocatable` less what its DaemonSet pods and static pods request, with no margin: these are counted in whole units, and 1% off one GPU would leave none. The Policy still sizes CPU and memory only;
- the pod's volumes can be used from it (see below).

**Volumes.** A pod bound to a zonal disk or to a local volume can only land where that volume is. For each PersistentVolumeClaim the pod mounts:

- a claim bound to a PersistentVolume asks the node to satisfy that volume's node affinity (`spec.nodeAffinity.required`), as the scheduler matches it. A volume pinned to one node leaves that node as the only candidate;
- a claim not bound yet asks the node to be in one of its StorageClass's `allowedTopologies`, when the class has some; otherwise it asks nothing;
- a claim that is gone, one bound to a volume that is gone, an unbound one whose class is gone, and a volume without node affinity ask nothing. So does a read of the claims, the volumes or the classes that fails: what it would have asked is not asked, and it never leaves a pod without a candidate.

Volumes belong to a pod, not to a workload: each replica of a StatefulSet has its own, possibly in different zones, and each counts with its own pod. A StatefulSet whose replicas are in two zones is therefore fitted to the zone with the smaller nodes. A workload without a pod is held only to the claims its pod template names (`persistentVolumeClaim.claimName`): the claims a StatefulSet creates from its `volumeClaimTemplates`, and those of generic ephemeral volumes, are known only once a pod mounts them, and are never guessed from their names.

**Where these are read.** From the workload's pods when it has any, from its pod template otherwise, never from both. A pod's spec is the template as admission left it: it also carries the node selector the `PodNodeSelector` admission plugin adds from the namespace, and whatever a mutating webhook adds (a node pool, a zone, a toleration), none of which the template shows. Every pod of the workload counts, whatever its phase (`Pending`, `Running`, `Succeeded`, `Failed`), unless it is terminating; a CronJob's pods are those of its Jobs. A pod belongs to the workload its owner references lead to, not to one whose selector merely matches its labels. The node a pod runs on is never read: where a pod runs is not what it asks for.

A workload without a pod, scaled to zero or between two runs, is matched with its pod template. An Argo Rollout that takes its template from a Deployment or a ReplicaSet through `workloadRef` has no template of its own: without a pod it is matched with the template it refers to. A bare pod is matched with its own spec. An identity with no member left has neither pod nor template, and every node `Ready` for 10 minutes and not cordoned is a candidate.

The 10 minutes are read from the node's `Ready` condition (`lastTransitionTime`), so a node that lives a few minutes never raises a Recommendation, and nothing is remembered between passes: a node that stops being `Ready` or is cordoned stops counting at once, and one that becomes `Ready` again waits 10 minutes again.

**What a node offers.** A candidate offers its `allocatable` less the requests of the pods that run nowhere else, its DaemonSet pods and the mirror pods of its static pods, less a margin of 1% of what is left, for CPU and for memory. A node with nothing left of either holds no pod and is no candidate.

**The capacity.** The capacity is one node's offer, for both resources. Only a candidate that holds the pod's floors (see below), CPU and memory at once, can be picked: the fit lowers no request below its floor, so a pod trimmed to any other node would still not fit it. Among those, the pod is fitted to the candidate on which it keeps the most, the one with the highest `min(1, free CPU / wanted CPU, free memory / wanted memory)`, where wanted is the pod request before the fit. Ties go:

1. under a Policy that keeps [integer CPU](#integer-cpu), to the node that holds the most of the pod once its qualifying containers are rounded up: the same ratio, with the rounded CPU as the wanted CPU;
2. to the higher sum of the two ratios;
3. to the larger CPU.

A node that holds the pod as it is therefore always wins, and nothing is trimmed; of several such nodes, one with room for the rounding to integer CPU wins. A pod no candidate holds whole gives up some of one resource on the node that leaves it most of both, and is never fitted to the CPU of one node and the memory of another.

**Pods that ask differently.** The pods of a workload need not ask the same of a node: during a rollout that moves the workload to another node pool the old and the new pods differ, and so may the members of an identity with several. Each distinct set of constraints has its own candidates and its own node, picked as above, and the capacity is, for CPU and for memory, the tightest of those nodes, so the Recommendation fits wherever one of the pods asks to land. One with no candidate, or with none that holds the floors, bounds nothing. A rollout to a larger pool is therefore fitted to the smaller pool until its last old pod is gone, and a pod left behind on an old pool bounds its workload for as long as it lives.

**No candidate.** With no candidate node, no capacity is known and nothing is fitted: a node pool scaled to zero, a selector no node satisfies yet, or nodes that all became `Ready` less than 10 minutes ago are not a capacity of zero. Nodes an autoscaler could add are not counted either.

**No candidate holds the floors.** When what the pod uses fits none of its candidates, nothing is fitted either, and the requests stay as computed, headroom included: no trimming makes the pod fit, and its usage is proof that a larger node held it.

The controller and the dashboard each read the cluster's Nodes and Pods at most once a minute. When the read fails, the pass computes without the stage and logs it once; a failed read is not kept.

**The pod request.** The pod request of a resource is the sum of the final requests of the identity's regular and sidecar containers. A container the Policy does not recommend — its request is kept, it has no usage to recommend from, or it is an excluded sidecar — counts with the request it runs with: the one it declares, or, when it declares a limit and no request, that limit, which the apiserver gives it as its request. A classic init container runs before the others and is fitted on its own.

**The fit.** When the pod request exceeds the capacity, every recommended container's request is lowered by one common factor so that the sum fits, rounded down to a whole millicore or MiB.

**The floor.** A request is never lowered below what its signals read — the highest of the usage percentile and the OOM floor, before headroom — nor below `minAllowed`. The fit therefore trims only headroom and coordination. Observed usage is itself proof that a node held the container, which keeps a cluster whose large nodes exist only on demand (node auto-provisioning, a pool scaled to zero) from being sized down to the small nodes present when the pass ran. A container its floor holds leaves the others to give up more. The floors together always fit the node picked, so the fitted pod does too.

A request the fit lowered was set by no signal: the `determined` fact of an `oomFloor` or `surge` stage is `false` then, as after a clamp.

**What the fit does not model.** Pod affinity and anti-affinity, topology spread constraints, host ports, the overhead of a runtime class, the number of volumes a node can attach, and the zone labels of a PersistentVolume that carries no node affinity. A pod held to a node by one of these can still get a request that node cannot hold: every rule left out adds candidates, so the bound is looser than the truth, never tighter.

A DaemonSet's pods must fit every node the DaemonSet targets rather than the largest one, so a DaemonSet's value over all nodes is left as computed; each of its [variants](#variants) is fitted to the nodes of its own size instead.

## LimitRanges

The apiserver rejects a pod whose containers break a LimitRange of its namespace, and refuses a resize toward such values. It validates the pod after the webhook has injected into it, so the webhook failing open does not help: it did not fail. A Recommendation therefore satisfies the LimitRanges of its namespace, whatever the Policy asks.

**What is read.** The controller and the dashboard read a namespace's LimitRanges when they assemble its identities, once per namespace per pass or Simulation. Only `type: Container` items count. A container must satisfy every LimitRange of its namespace, so the bounds of a resource are the highest `min`, the lowest `max` and the lowest `maxLimitRequestRatio` across them. When the read fails, the namespace's identities are computed without bounds and the failure is logged once for the namespace. The webhook reads no LimitRange: one created or changed between two passes is honoured from the next pass on.

**Defaults.** The apiserver completes a pod's missing requests and limits with the namespace's `defaultRequest` and `default` before the webhook sees it. The chain sizes each container as completed that way, so `keepLimit`, `keepLimitRequestRatio` and the guard work from the limit the pod is admitted with rather than from none. A container declaring a limit and no request is not given the default request: the apiserver has already set its request to its limit.

**Differing defaults.** When several LimitRanges default different limits for a resource, which one a container gets depends on the order the apiserver lists them in, which nothing fixes. The chain sizes a container that declares no limit with the lowest of them, and the Recommendation sets that limit explicitly, even under `keepLimit`, so the pod is the same whichever LimitRange is applied first. Where the defaults agree, or one LimitRange alone defaults a limit, the limit is left to the default. Differing default requests need no such rule, since the Recommendation sets the request of every resource it recommends; the chain reads the highest of them where it reads a declared request (the ratio `keepLimitRequestRatio` keeps, and a container the node fit counts without sizing).

**The request.** After the node fit, a stage raises the request to the `min` and caps it at the `max`. When the container keeps its limit (`keepLimit`, or `keepLimitRequestRatio` without a ratio to keep) and a `maxLimitRequestRatio` applies, the stage also raises the request to the lowest value the ratio admits under that limit: the limit holds and the request rises to meet it, so the container gets no less than it had.

**The limit.** After the limit strategy and the limit adjusters, and before the guard:

- a limit is capped at the `max` and at what the ratio admits over the request, and raised to the `min`. So a derived limit above the ratio is lowered to request × ratio, and a kept limit above the `max` is set to the `max`;
- a container cannot stay without a limit where the namespace sets a `max` or a ratio for the resource, or defaults a limit: the apiserver would reject the pod, or run again after the webhook and hand the default back. `noLimit` therefore removes the limit only where the namespace asks for none and defaults none. Elsewhere the limit is set to the most permissive value the namespace admits: the `max` when there is one, otherwise the larger of the default limit and the request, and with a ratio never more than request × ratio;
- a kept limit that came from differing defaults is set, as described above.

**Precedence of bounds.** Bounds apply in the order of the chain, and a later one wins:

| Bound | Gives way to |
|-------|--------------|
| OOM floor | `maxAllowed`; the LimitRange's `max` |
| `minAllowed` | `maxAllowed`; the LimitRange's `max` |
| `maxAllowed` | the LimitRange's `min`, and the request a kept limit needs under the LimitRange's ratio |
| Node fit | its own floor (what the signals read, `minAllowed`); the LimitRange's `min` and ratio |
| The node fit's floor | the LimitRange's `max` |
| LimitRange | nothing: the apiserver would reject the pod |

A request a LimitRange moved was set by no signal: the `determined` fact of an `oomFloor` or `surge` stage is `false` then, as after a clamp.

The rounding to [integer CPU](#integer-cpu) follows the LimitRange and overrides none of these bounds: it moves a CPU request only within `maxAllowed`, the node the node fit picked and the LimitRange's `min` and `max`, and never lowers it below the node fit's floor.

What the bound does not model: `type: Pod` items, which bound the sum of a pod's containers, and `PersistentVolumeClaim` items. A pod a `Pod` item rejects is not prevented here. A resource the Recommendation does not size (`keepRequest`, or no usage to recommend from) is left as the pod declares it and as the namespace defaults it, whatever the namespace then makes of it.

## Integer CPU

Under the kubelet's static CPU manager policy, a container gets exclusive cores only when its pod is Guaranteed and its CPU request is a whole number of CPUs equal to its CPU limit. A request recommended at `1870m` for a container declared with `cpu: "2"` keeps the pod Guaranteed under `equalsToRequest` or `keepLimitRequestRatio`, but the container moves to the shared pool at its next start. A Policy that sets [`keepIntegerCPU: true`](../reference/policy.md#specrightsizingkeepintegercpu) keeps such requests integer. Without it, nothing is rounded.

**Which containers.** A container qualifies when it declares a CPU request that is a whole number of CPUs, at least 1, and a CPU limit equal to it, as the identity holds it once completed with the namespace's [LimitRange defaults](#limitranges). Nothing exposes a node's CPU manager policy, so the shape of the container is what tells: `cpu: "2"` for both qualifies, `1500m` does not, nor does a request below its limit or a container without a CPU limit. A container that declares a CPU limit and no CPU request does not qualify either, although the apiserver gives its pods a request equal to the limit: declare both.

**The rounding.** The CPU request of a qualifying container is rounded up to the next integer CPU: `1870m` becomes `2`, `2100m` becomes `3`, `300m` becomes `1`. It is the last stage of the CPU request side, so it rounds the request the node fit and the LimitRange left. Memory is not touched.

**Bounds.** The request is not rounded up when that would pass one of:

- the Policy's `maxAllowed`;
- what the node the [node fit](#node-fit) picked holds beside the pod's other containers, where the pod is fitted. The capacity bounds the pod, so qualifying containers are rounded in the order the pod lists them, each within what the others leave at that point. A classic init container, which runs alone, has the whole capacity;
- the `max` of the namespace's LimitRanges.

It is then rounded down, but never below what the container uses: the floor of the [node fit](#node-fit), what the signals read before headroom. With `maxAllowed: 2500m`, a request of `2280m` made of `1900m` of usage and 20% of headroom becomes `2`; a request of `2100m` that is all usage stays `2100m`. Nor is it rounded down below 1 CPU, below `minAllowed`, or below the `min` of the namespace's LimitRanges. When no whole number of CPUs fits between those and the bound above, the request stays as the earlier stages left it, unrounded, and the container will not get exclusive cores. That is also what happens when a LimitRange's `max` has already cut the request below what the container uses: the capped request stands.

**The node.** The rounding is not held to a node picked without it. The node fit picks its node knowing what the rounding would ask for: when a candidate holds the pod with every qualifying container rounded up, the pod is fitted to such a node and each is rounded up; otherwise, of the candidates that hold the pod as it is, the one with the most CPU is picked, which leaves the rounding the most room. Keeping more of what the pod wants still comes first: a node on which the pod would have to give up more CPU or memory is not picked for the sake of an integer. A pod that is not fitted, because no candidate holds what it uses, is rounded up without regard to any node.

**The limit.** The limit strategy runs on the rounded request. The Policy CRD requires `keepIntegerCPU` to come with `equalsToRequest` or `keepLimitRequestRatio` on CPU, and a qualifying container's ratio is 1, so its CPU limit equals the rounded request under either. The pod is Guaranteed only if its memory limit equals its memory request too, in every container: use one of the same two strategies for memory on a workload declared Guaranteed. The CRD cannot check that a pod is Guaranteed.

The stage is traced when the request was not already an integer: with the request it rounded (`from`), and, when it rounded down or left the request as it was, the bound that stopped it rounding up (`bounded`). A request it changed was set by no signal.

## DaemonSets and node sizes {#variants}

Every workload is sized from its busiest pod, which suits replicas any node may hold. A DaemonSet's pod stays on one node for life, and what it uses often follows the node: an agent watches more pods and ships more logs on a large node than on a small one. Sized from its busiest pod alone, a DaemonSet makes every node reserve what the largest node's pod needs. So a DaemonSet's Recommendation holds, beside the value computed over all its nodes, one **variant** per node size.

**Node size.** A node's size is its `capacity.cpu` in whole cores and its `capacity.memory` rounded to the nearest GiB, written `<cores>c-<GiB>Gi`: `8c-31Gi`. Nodes of one size are treated alike whatever their instance type, and two capacities a GiB apart are two sizes. The recording rules derive it from kube-state-metrics ([`k8s_sustain:node_size`](../reference/recording-rules.md#k8s_sustainnode_size)) and the controller from the Node object; a test holds the two to the same rounding.

**A variant** is the chain above run on one size's own evidence, under the Policy's settings unchanged:

- the usage percentile of the busiest pod among those on nodes of that size, and the [surge](#surge) it held;
- the OOM kills that happened on nodes of that size, with the limit each happened at. A kill the controller sees live counts for the size of the node it happened on, and for the value over all nodes.

The per-size inputs come from the [per-size recording rules](../reference/recording-rules.md#signal-contracts), in the same queries as the inputs over all nodes. A shard of DaemonSets sized per node size counts one more set of samples per node size in the cluster against `--query-shard-max-samples`.

**Trust.** A size is dated from when the DaemonSet began to have data for it, stored as the variant's `since`. The variant holds no values until the size has been seen for 4 hours, or for the Policy's window when that is shorter: the longer of its CPU and memory windows, and never less than the 10 minutes of the [workload-age gate](#stages). So a Policy with the default 168h windows trusts a size after 4 hours, one whose longest window is `1h` after 1 hour, and one with `5m` windows after 10 minutes. A size waits longer than a new workload because the value over all nodes is there meanwhile, computed on the whole window, while the per-size recording rules start with no history: trusted after 10 minutes, a variant would first lower the DaemonSet's requests on 10 minutes of samples. An OOM kill on a node of that size excuses its age, as one excuses a Too young workload.

**A size without data.** A size has data when at least one of its resources has something to recommend from. When a pass computes the DaemonSet and has none for a size it holds a variant of, that variant's `since` is unset, and what happens to its values depends on the nodes:

- the cluster still has a node of the size: the variant loses its values and its pods get the value over all nodes, resized or evicted to it like any other change. Pods are running there and nothing is recorded for them, which is what the per-size recording rules do when [their two kube-state-metrics series](../getting-started/prerequisites.md#prometheus) stop arriving; a kept value would never be corrected. The size stays listed, without values;
- the cluster has no node of the size: nothing is expected to be recorded, and the variant keeps its values for the node that comes back (see below).

When data returns the size is first seen again: `since` is set to that pass, and the size waits the whole trust period, however long it had been trusted before. Its samples from before the gap may have left the window, and the variant would otherwise be computed from those of the last minutes. Until then a size that lost its values stays on the value over all nodes, and a size that kept them keeps them unchanged. An OOM kill on the size excuses the wait as ever.

This is the whole variant's rule. A single resource without data, in a variant that still has data for the other, [keeps its stored value](workload-recommendations.md#a-resource-without-data) like any other Recommendation's: there the size is still reporting. A whole variant is dropped rather than kept because it has what an identity without data lacks, the value over all nodes, computed from current samples. A pass that cannot read its inputs, or computes nothing for the DaemonSet, changes no variant.

**Fit.** Each variant is [fitted](#node-fit) to its own size: to the lowest, over that size's `Ready`, uncordoned nodes, of `allocatable` less the requests of the pods the other DaemonSets run there and of the node's mirror pods, less the same margin of 1%, with the same floor. Each resource is bounded on its own, and a node of the size counts as soon as it is `Ready`: the DaemonSet's pod is already on it. The value over all nodes is never fitted. Under `nodeFit: Disabled` no variant is fitted either.

**A size with no node left** keeps its variant for `--recommendation-retention` (default 168h) after the cluster last had a node of that size, recomputed while its window still holds samples. Then it is dropped, and not created again until a node of that size is back. A node of the size that returns within that time gets the kept values; once the window held no sample of the size, they are recomputed only when the returning data is trusted again.

**The Recommendation over all nodes** is computed and stored as for any other workload, in `status.containers`. The variants are stored beside it, in [`status.variants`](workload-recommendations.md#schema), where `kubectl get wlrec <name> -o yaml` shows them.

**Which one a pod gets.** A pod of the DaemonSet gets the variant of its node's size, when it is created and for as long as it runs:

- the webhook reads the node the pod is created for, its `spec.nodeName` or else the one node the DaemonSet controller pins it to with a required node affinity on `metadata.name`, sizes that node from its cache of Nodes, and injects that size's variant;
- the controller judges each running pod against the variant of the node it runs on: what it is resized to in place, whether it is evicted, whether it counts stale, and whether it is evidence that replacements arrive healthy. Two pods of one DaemonSet on nodes of different sizes are held to different values, and neither is stale for differing from the value over all nodes.

A pod gets the value over all nodes instead whenever its node's size is not known for certain or has no trusted variant: a size never seen or not trusted yet, a node the webhook's cache does not hold yet, a node that no longer exists or reports no capacity, a pod that names no node or may land on several. A pod on a large node given a small node's variant would be under-sized, so every doubt ends on the value over all nodes. A container the variant does not size takes its value over all nodes too, and so does a resource: a variant holding memory alone, as one created by a live OOM kill on a size with no usage recorded yet, gives its pods its memory and the CPU request and limit over all nodes. A resource is taken whole, request and limit together.

A variant is served under the rules of the Recommendation it is part of, and never without it: only to pods of the Policy that [computed](workload-recommendations.md#a-recommendation-is-served-only-to-its-policy) it, and only before the object's [`servableUntil`](workload-recommendations.md#how-long-a-recommendation-is-served).

When a size becomes trusted, its pods move from the value over all nodes to the variant. That is usually a decrease, and it goes through the [downsize threshold](../reference/policy.md#downsize-threshold) like any other. A node the controller cannot read fails that DaemonSet's apply for the pass, which is retried, rather than moving its pods to the value over all nodes on a guess.

**Opting out.** A Policy with [`daemonSetSizing: AllNodes`](../reference/policy.md#specrightsizingdaemonsetsizing) computes, stores and applies the value over all nodes alone, and removes the variants its DaemonSets hold. A pod created after the Policy is set so gets the value over all nodes at once, whatever variants are still stored; running pods move to it at the Policy's next pass.

**Without the node-size series.** The per-size rules need `kube_pod_info` and `kube_node_status_capacity` from kube-state-metrics (see [Prerequisites](../getting-started/prerequisites.md#prometheus)). Without them they record nothing: every DaemonSet keeps its one Recommendation over all nodes, and each pass logs the DaemonSets it has usage for and no per-size data.

**Where to see them.** The dashboard's [workload detail](../guides/dashboard.md#by-node-size) lists the stored variants by node size under the Recommendation over all nodes, and a [Simulation](../guides/dashboard.md#policy-simulator) of a DaemonSet computes them the same way. Its [history](#history) is over all nodes. The [recommended-value gauges](../reference/metrics.md#recommendations) carry one series per trusted size, under `node_size`.

## Diagram

```mermaid
flowchart LR
    G[workload-age gate<br/>≥10 min, bypassed on OOM] --> K[keepRequest<br/>skip resource] --> Q[Prometheus query<br/>percentile over window]
    Q --> S[surge<br/>level held, max with percentile]
    S --> F[OOM floor<br/>memory only]
    F --> CP[capped<br/>derived limit]
    CP --> H[+ headroom]
    H --> C[clamp min/max]
    C --> O[HPA overhead]
    O --> R[replica anchor<br/>CPU only]
    R --> C2[clamp min/max again]
    C2 --> NF[node fit<br/>whole pod]
    NF --> LRQ[LimitRange<br/>min, max, ratio]
    LRQ --> W[integer CPU<br/>CPU only, opt-in]
    W --> L[limit strategy]
    L --> LA[capped<br/>kept limit]
    LA --> LRL[LimitRange<br/>max, ratio, default]
    LRL --> GU[guard<br/>limit ≥ request]
    GU --> OUT[ContainerRecommendation]
```

## Worked example

Configuration:

```yaml
apiVersion: k8s.sustain.io/v1alpha1
kind: Policy
metadata:
  name: example
spec:
  rightSizing:
    autoscalerCoordination:
      enabled: true
    resourcesConfigs:
      cpu:
        window: 168h
        requests:
          percentile: 95
          headroom: 10
          minAllowed: 50m
          maxAllowed: 4000m
        limits:
          keepLimitRequestRatio: true
```

Per-pod CPU p95 over 168h: `100m`. No surge: the HPA targets CPU. Headroom 10% → `110m`. Within clamp `[50m, 4000m]` → `110m`. HPA targets CPU at 70% utilization → overhead factor `(100 / 70) × 1.10 ≈ 1.57` → `173m`. No `replicaBudgetAnchor` → unchanged. Within the clamp again → `173m`. Existing limit was 2× request → new limit `346m`.

The stored trace of that container reads:

```yaml
trace:
  app:
    cpu:
      request:
      - stage: percentile
        value: 100m
      - stage: headroom
        value: 110m
      - stage: clamp
        value: 110m
      - stage: coordination
        value: 173m
        facts:
          overheadFactor: "1.571"
      limit:
      - stage: keepLimitRequestRatio
        value: 346m
        facts:
          ratio: "2"
```

## Trace

The trace is the record of how a Recommendation was derived. `recommender.Compute` returns it alongside the values, for every container: per resource, two ordered lists of the stages that actually ran, `request` then `limit`. Each entry names its stage and holds its value — what a signal contributed, or the request or limit after any other stage — or `removed: true` for a stripped limit, plus the stage's own facts as key/values:

| Stage | Side | Value | Facts |
|-------|------|-------|-------|
| `percentile` | request | the usage percentile, at full precision | — |
| `surge` | request | the highest level held over the hold, at full precision | `hold` (the hold it was read over: `surgeHold`, or the resource's window when that is shorter), `determined` (the surge set the final request: it was above the percentile and no later stage replaced the value) |
| `oomFloor` | request | the floor, before headroom | `determined` (the floor set the final request), `anchor` (`peak` or `killedAtLimit`), `killedAtLimit`, `liveKillAt` (a kill the OOM watcher saw) |
| `capped` | request | what the cap asks of the request, before headroom, at full precision: 1.2 times the limit the container was capped at over the strategy's ratio, or the ceiling | `cappedAtLimit` (the highest limit the container was capped at in the last 24 h), `bounded` (`ceiling`, when twice what the base signals set held it), `determined` (it set the final request) |
| `headroom` | request | after headroom, rounded up | — |
| `clamp` | request | after `minAllowed`/`maxAllowed` | — |
| `coordination` | request | after the factors and the second clamp | `overheadFactor`, `replicaFactor` (CPU with a `replicaBudgetAnchor`), `scaled` (what the factors produced, when the clamp replaced it) |
| `nodeFit` | request | the request fitted to the largest node the pod can land on | `capacity` (what the node the pod was fitted to has left of the resource), `candidates` (how many nodes the pod can land on: those of the pods the capacity comes from, when the identity's pods ask differently; absent for a DaemonSet's variant), `placement` (where what the pod asks of a node was read: `pods`, or `template` for a workload without a pod; absent for a DaemonSet's variant and for an identity with no member left), `podRequest` (the requests judged against it, before the fit: the pod's, or a classic init container's own), `floor` (set when the floor held this container above its share). The capacity is always that of a node holding the pod's floors |
| `limitRange` | request | the request within the namespace's LimitRanges | the bounds that moved it: `min`, `max`, `ratio` (it was raised to meet a kept limit) |
| `integerCPU` | request (CPU) | the request rounded to an integer CPU, or the request as it was when no integer CPU fits its bounds | `from` (the request before rounding), `bounded` (what stopped it rounding up, when it rounded down or could not round: `maxAllowed`, `capacity`, the node the pod is fitted to, or `limitRange`). A value equal to `from` means it could not round |
| `keepLimit`, `noLimit`, `equalsToRequest`, `requestsLimitsRatio`, `keepLimitRequestRatio` | limit | the limit the strategy set; for a kept limit the container's own, absent when it has none | `ratio` |
| `capped` | limit | what the cap asks of the limit, before rounding up to a whole millicore or MiB, whether or not that raised the limit: 1.2 times the limit the container was capped at, or the ceiling | `cappedAtLimit`, `bounded` (`ceiling`, when twice the limit the strategy set held it) |
| `limitRange` | limit | the limit within the namespace's LimitRanges | the bounds that moved it: `min`, `max`, `ratio`, `default` (the default limit a missing limit was set from), `lowestDefault` (the lowest of the namespace's differing default limits, which a kept limit was set to) |
| `guard` | limit | the request the limit was raised to | — |

The last `request` stage holds the request. The last `limit` stage need not hold the limit: a limit-side signal's stage records what it contributed even when that stayed below the limit the strategy set. The Recommendation holds both. The `nodeFit` stage appears exactly when it lowered the request, a `limitRange` stage exactly when it changed the request or the limit, or set a limit the namespace's differing defaults would otherwise decide, the `integerCPU` stage exactly when a qualifying container's request was not an integer already, and the `guard` stage exactly when it changed the limit. A new signal brings its own stage and facts, with no change to the `WorkloadRecommendation` schema or the dashboard, which shows a stage it does not know under its own name.

The controller stores the trace in `status.trace` of the identity's `WorkloadRecommendation` together with the values, never on its own (see [Schema](workload-recommendations.md#schema)), and reads the `oomFloor` stage for its own metrics, so nothing re-derives a stage after the fact. The dashboard shows it per container on the workload detail page and reads the **Coordinated** factors of its list rows from the `coordination` stage.

One stage is not `Compute`'s. When a pass has no data for a resource, no signal justifying a request for it, `Compute` returns no value and no trace for it, and says so; the controller's record then keeps what the `WorkloadRecommendation` holds for that resource and closes its stored trace with a stage of its own:

| Stage | Side | Value | Facts |
|-------|------|-------|-------|
| `retained` | request | the request kept from the resource's last computation | `since` (the time of the first pass that kept it) |

The stages before it are those of that last computation, the limit's included. See [A resource without data](workload-recommendations.md#a-resource-without-data) for when a value is kept.

**Pod-level stages ignore retained values.** The [node fit](#node-fit) and its floor, and the capacity the rounding to [integer CPU](#integer-cpu) stays within, sum what the pass computed. A resource the pass had no data for is counted like one the Policy does not recommend, at the request its container runs with (the one it declares, or its limit when it declares no request), even when the `WorkloadRecommendation` retains another value for it.

A [Simulation](../guides/dashboard.md#policy-simulator) computes a trace of its own, which the Simulator shows with its values, and never has a `retained` stage: a resource without data has no value there. The workload detail page shows only the stored trace, since what explains the applied values is what the controller stored.

## History

A Simulation's history is the recommendation it would have computed at each past instant of a chart range. A point at an instant is the full chain — request side and limit side, every stage above — run on what every signal read as of that instant: the usage percentile over the window ending then, the surge over the hold ending then, the limit the container had been capped at in the 24 h before then, and the OOM floor as it stood then, so a kill raises the history from its instant on and no earlier. The instant is also what the stages compute as of. Four things are today's rather than the instant's, because none has a history: the autoscaler a coordinated identity is scaled against, the nodes every instant is [fitted](#node-fit) to, each instant to the one on which its pod keeps the most, the [LimitRanges](#limitranges) of the namespace, which bound every instant and whose defaults complete the containers, and the containers' own requests and limits, which `keepLimit` and `keepLimitRequestRatio` derive the limit from, which a container the Policy does not recommend counts with in the node fit, and which say whether a container declares [integer CPU](#integer-cpu). Over a range back from now, the history's last instant is the instant the Simulation computes as of, so its last point is the Simulation's own value; over an absolute range (`fromTs`/`toTs`), its last instant is the range's end.

The history is read in one range read per signal: each signal's own shard query, the one the batch above runs, evaluated by Prometheus as a range query over the chart range, under the same sharding, retries and fallback. A shard costs the signal's samples per container at every instant of the range, against the same budget. The OOM signal's range read also carries the kills the chart marks, read from the [`k8s_sustain:container_oom_kills`](../reference/recording-rules.md#k8s_sustaincontainer_oom_kills) rule. The step between instants is derived from the range so a history holds at most about 300 instants; the step the dashboard asks for is only the finest it gets. Running the chain at each instant reads nothing more: no stage of it queries Prometheus.

A history that cannot be read, for instance a range that loads more samples than Prometheus allows, costs the Simulation its charts, never its values.

The workload detail page reads the same history, under the governing policy's settings, for one line only: what the usage signal read at each instant, drawn next to the replica average (see [Two usage lines](../guides/dashboard.md#two-usage-lines)). Nothing is computed from it there; the page shows the stored recommendation.

## Choosing a percentile

The percentile knob (`spec.rightSizing.resourcesConfigs.<cpu|memory>.requests.percentile`) maps directly to a `quantile_over_time(p, …)` against the recording rule. Pick by intent, not by gut feel:

| Percentile | Use when…                                                                                     | Risk                                                                       |
|------------|-----------------------------------------------------------------------------------------------|----------------------------------------------------------------------------|
| **p50**    | Cost-optimised batch workloads where short-lived saturation is acceptable.                    | Half of all samples exceed the request → frequent CPU throttling, OOMs.    |
| **p90**    | Stable services with a known traffic profile and a small tail.                                | The top 10% of samples sit above the request — fine if your SLO allows it. |
| **p95**    | Default for most online services. Trades the long tail for ~5% of moments above request.     | Tail-heavy workloads (cron-driven spikes) still get throttled at peak.     |
| **p99**    | Latency-sensitive services where throttling is a customer-visible regression.                 | Provisions for the rare bad minute — usually still 20–40% under p100.      |
| **p100**   | Memory on workloads that cannot tolerate even a single OOM (databases, queue brokers).        | Pays for the worst observed sample over the window — most expensive choice.|

Two practical patterns:

- **CPU p95 + Memory p100** — sane default for production services. CPU is throttle-able, so the tail is acceptable; memory isn't, so you pay for the peak.
- **Lower percentile + higher headroom** — `percentile: 90, headroom: 30` produces a smoother request than `percentile: 99, headroom: 0` even though both target the same effective request, because the headroom gives the kernel room to absorb spikes that no quantile sees. Prefer this when your usage pattern has rare large spikes that aren't representative of steady-state load.

Window length matters too: a 7-day window dampens what a 24h window catches.

**What the percentile no longer has to cover.** The [surge](#surge) reads what a long window is slow on, so neither the percentile nor the window has to be chosen for it:

- a rise that stays reaches the request 9 minutes after it, not once it fills the top of the window;
- a daily CPU peak of 9 minutes or more is reserved by the surge's hold, under any percentile;
- a memory request holds the last `surgeHold`'s highest working set, under any percentile.

The percentile still decides everything shorter or older: how much of the CPU spikes under 9 minutes the request covers, and how much of the window beyond the hold it remembers. `percentile: 100` on memory keeps the window's peak where the surge keeps a day's.

The OOM floor (step 5) protects you regardless of percentile when memory pressure becomes terminal.

## Where each knob lives

- Percentile, surge hold, headroom, clamps: [`spec.rightSizing.resourcesConfigs`](../reference/policy.md#cpurequests-memoryrequests).
- HPA overhead and replica anchor: [`spec.rightSizing.autoscalerCoordination`](../reference/policy.md#specrightsizingautoscalercoordination). Detection rules and rationale in [Autoscaler Coordination](autoscaler-coordination.md).
- Node fit: [`spec.rightSizing.nodeFit`](../reference/policy.md#specrightsizingnodefit).
- DaemonSet variants: [`spec.rightSizing.daemonSetSizing`](../reference/policy.md#specrightsizingdaemonsetsizing).
- LimitRanges: no Policy setting. The namespace's own LimitRanges always apply — see [LimitRanges](#limitranges).
- Integer CPU: [`spec.rightSizing.keepIntegerCPU`](../reference/policy.md#specrightsizingkeepintegercpu).
- Limits derivation, and what a capped container gets: [`spec.rightSizing.resourcesConfigs.<cpu|memory>.limits`](../reference/policy.md#cpulimits-memorylimits).
- Recording rules backing the percentile and surge queries: [Recording Rules](../reference/recording-rules.md).
