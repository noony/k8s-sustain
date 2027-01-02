<!-- Source of truth: api/v1alpha1/policy_types.go -->

# Policy CRD

`Policy` is a cluster-scoped custom resource that defines how workloads should be right-sized.

```yaml
apiVersion: k8s.sustain.io/v1alpha1
kind: Policy
```

---

## Full example

```yaml
apiVersion: k8s.sustain.io/v1alpha1
kind: Policy
metadata:
  name: production-rightsizing
spec:
  selector:
    namespaces: [production]
  rightSizing:
    recommendOnly: false        # set true to dry-run just this policy
    excludeInitContainers: false
    nodeFit: Largest            # Disabled leaves requests as computed
    daemonSetSizing: PerNodeSize # AllNodes computes one value for every node
    keepIntegerCPU: false       # true keeps integer CPU requests integer (static CPU manager)
    update:
      types:
        deployment: Ongoing
        statefulSet: Ongoing
        daemonSet: Ongoing
        argoRollout: Ongoing
        cronJob: OnCreate
        job: OnCreate
        pod: Ongoing
      eviction:
        ignoreAutoscalerSafeToEvictAnnotations: false
        lastReadyPod: Keep
      maintenance:              # leave out to apply at any time
        timeZone: Europe/Paris
        windows:
          - days: [Mon, Tue, Wed, Thu, Fri]
            start: "22:00"
            duration: 8h
            allow: Everything
          - start: "00:00"      # always open: increases in place at any time
            duration: 24h
            allow: IncreaseInPlace
    autoscalerCoordination:
      enabled: true
      replicaBudgetAnchor: 0.10
    resourcesConfigs:
      cpu:
        window: 168h
        requests:
          percentile: 95
          surgeHold: 24h        # "0" turns the surge off for the resource
          headroom: 10
          minAllowed: 10m
          maxAllowed: 4000m
        limits:
          keepLimitRequestRatio: true
          whenCapped: Raise     # Ignore leaves a capped container's limit alone
        downsizeThreshold:
          percent: 5
          minDecrease: 10m
        upsizeThreshold:
          percent: 5
          minIncrease: 10m
      memory:
        window: 168h
        requests:
          percentile: 95
          surgeHold: 24h
          headroom: 20
          minAllowed: 32Mi
          maxAllowed: 8Gi
        limits:
          equalsToRequest: true
        downsizeThreshold:
          percent: 5
          minDecrease: 15Mi
        upsizeThreshold:
          percent: 5
          minIncrease: 15Mi
```

---

## `spec.selector`

Restricts which namespaces and workloads this policy applies to. The selector only **narrows**: a workload must also opt in with the `k8s.sustain.io/policy` annotation (see [Resolution order](annotation.md#resolution-order)). The controller, webhook, dashboard and OOM watcher decide it in one place (`internal/governance`), so they all honour the same selector.

The controller, webhook, OOM watcher and dashboard also honour the operator-level global `--excluded-namespaces` flag (see [CLI reference](./cli.md#global-flags)); a workload in an excluded namespace is never managed regardless of selector configuration. A malformed `spec.selector.labelSelector` (one the CRD admits but Kubernetes cannot parse, such as an unknown operator) matches no pod template, so the policy governs no workload, a Departed one included. The webhook fails open rather than denying a pod that opts into it: whichever level the pod opts in at, it is admitted without resources injected and the webhook logs a warning with reason `selector-invalid`.

### `spec.selector.namespaces`

A list of namespace names to target. An empty list matches all namespaces. Duplicate entries are collapsed — naming a namespace twice targets it once, not twice.

```yaml
spec:
  selector:
    namespaces:
      - production
      - staging
```

### `spec.selector.labelSelector`

A standard Kubernetes [label selector](https://kubernetes.io/docs/concepts/overview/working-with-objects/labels/#label-selectors) that restricts which workloads are governed by this policy. An empty selector matches all workloads in the targeted namespaces.

It matches the **pod template's** labels — `spec.template.metadata.labels` (a CronJob's `spec.jobTemplate.spec.template.metadata.labels`, a bare Pod's own `metadata.labels`), the labels every pod of the workload carries — never the workload object's own `metadata.labels`. Labels that only the `Deployment` carries select nothing; put them on its pod template.

The Policy CRD rejects a selector that names a label a controller adds after the pod template is written, in `matchLabels` or as a `matchExpressions` key, whatever the operator:

| Label | Added by |
|-------|----------|
| `pod-template-hash` | the Deployment controller, to its ReplicaSets' pods |
| `rollouts-pod-template-hash` | Argo Rollouts, to its ReplicaSets' pods |
| `controller-revision-hash` | the StatefulSet and DaemonSet controllers, to their pods |
| `pod-template-generation` | the DaemonSet controller, to its pods |
| `statefulset.kubernetes.io/pod-name`, `apps.kubernetes.io/pod-index` | the StatefulSet controller, to its pods |
| `controller-uid`, `job-name`, `batch.kubernetes.io/controller-uid`, `batch.kubernetes.io/job-name` | the Job API, to a Job's own pod template |
| `batch.kubernetes.io/job-completion-index` | the Job controller, to an Indexed Job's pods |

Each is on some of the objects the controller, the webhook and the OOM watcher match and not on others: a Deployment's pod template has no `pod-template-hash` but its running pods do, and a standalone Job's pod template has `job-name` while a CronJob's job template does not. A selector on one would have the controller govern a workload whose pods the webhook refuses, or the other way round. k8s-sustain itself adds no label to pods: the [`k8s.sustain.io/owner-name`](annotation.md#annotations-and-labels) annotation is read where you set it, never copied to a label.

A Policy whose `labelSelector` names one of these labels is rejected when it is created or its selector is changed. Select on labels you put on the pod template yourself.

```yaml
spec:
  selector:
    labelSelector:
      matchLabels:
        team: platform
      matchExpressions:
        - key: app
          operator: In
          values: [api, worker]
```

---

## `spec.rightSizing`

### `spec.rightSizing.update`

#### `spec.rightSizing.update.types`

Defines which workload kinds are managed and in what mode. Omitting a kind means that kind is unmanaged by this policy.

| Field | Type | Description |
|-------|------|-------------|
| `deployment` | `OnCreate` \| `Ongoing` | Manages `Deployment` objects |
| `statefulSet` | `OnCreate` \| `Ongoing` | Manages `StatefulSet` objects |
| `daemonSet` | `OnCreate` \| `Ongoing` | Manages `DaemonSet` objects |
| `argoRollout` | `OnCreate` \| `Ongoing` | Manages Argo Rollouts `Rollout` objects |
| `cronJob` | `OnCreate` \| `Ongoing` | Manages `CronJob` objects |
| `job` | `OnCreate` \| `Ongoing` | Manages standalone `Job` objects |
| `pod` | `OnCreate` \| `Ongoing` | Manages bare pods that opt in via `k8s.sustain.io/owner-name` (no controller owner). Never evicted in either mode — nothing would recreate the pod; `Ongoing` resizes the running pods in place on k8s ≥ 1.33, with full coverage of `restartPolicy: Never`/`OnFailure` (Airflow's default) only on k8s ≥ 1.35. See [Standalone Pods & Identity Grouping](../guides/standalone-pods-and-grouping.md) |

See [Update Modes](../concepts/update-modes.md) for the difference between `OnCreate` and `Ongoing`.

#### `spec.rightSizing.update.eviction`

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `ignoreAutoscalerSafeToEvictAnnotations` | bool | `false` | Evict pods even when annotated `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"`. By default such pods are never evicted; in-place resizes are unaffected either way |
| `lastReadyPod` | `Keep` \| `Evict` | `Keep` | What happens to an eviction that would leave the workload with no Ready pod: the pod is Ready and no other live pod of the workload is. `Keep` withholds it: the pod stays on its current resources, the workload shows as Drifted, and the recommendation reaches the pod through an in-place resize or its next replacement (a rollout, a node drain). `Evict` goes ahead, and the workload serves nothing until the replacement is Ready. A pod that is not Ready is evicted either way, PodDisruptionBudgets are not read for this rule, and in-place resizes are unaffected. See [Eviction safeguards](../concepts/update-modes.md#eviction-safeguards) |

#### `spec.rightSizing.update.maintenance`

When a recommendation may be applied to running pods. Without it, or with no
window, at any time. See
[Maintenance windows](../concepts/update-modes.md#maintenance-windows) for what
each value of `allow` lets through.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `timeZone` | string | `UTC` | IANA name of the time zone the windows are read in, such as `Europe/Paris`. Requires `windows`. With a name that does not exist no window opens, nothing is applied to running pods, and the policy's `Ready` condition is False with the reason `InvalidTimeZone` |
| `windows` | list, at most 8 | none | The windows. Outside all of them nothing is applied to a running pod; when several are open, the one that allows the most wins |
| `windows[].days` | list of `Mon` … `Sun` | every day | The days the window opens on |
| `windows[].start` | `HH:MM` | required | When it opens, on the wall clock of the time zone |
| `windows[].duration` | minutes or hours | required | How long it stays open, from `5m` to `168h`. It may pass midnight. The end is read on the wall clock too: `00:00` for `24h` covers the whole day also when the clocks change. A start or an end in the hour the clocks skip is the moment they change, and a window that lies wholly in that hour does not open that day |
| `windows[].allow` | `Everything` \| `ResizeInPlace` \| `IncreaseInPlace` | `Everything` | What is applied while it is open: everything, evictions included; the in-place resizes that restart no container; or only the increases among those |

With no window open, a pod whose usage rises or that was OOM-killed keeps what
it runs. A window with `start: "00:00"`, `duration: 24h` and
`allow: IncreaseInPlace` keeps in-place increases at all hours.

### `spec.rightSizing.autoscalerCoordination`

Shapes per-pod requests when an HPA or KEDA `ScaledObject` targets the
workload, so the autoscaler's utilization signal stays meaningful. See
[Autoscaler Coordination](../concepts/autoscaler-coordination.md) for the
formulas and detection rules.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enables the overhead formula `(100 / hpa_target_pct) × 1.10` for CPU/memory resources targeted on `averageUtilization`. |
| `replicaBudgetAnchor` | float (0.0–1.0) | unset | Optional. Enables CPU replica-budget correction. The fraction into `[minReplicas, maxReplicas]` at which the workload should sit at steady state (typical: `0.10`). When unset, replica correction is disabled. |

### `spec.rightSizing.nodeFit`

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `nodeFit` | `Largest` \| `Disabled` | `Largest` | `Largest` keeps the requests of a pod within what the largest node the pod can land on holds, never lowering a request below what its signals read nor below `minAllowed`, and only to a node that holds the pod at those floors: a pod that uses more than any such node holds is left as computed. The nodes a pod can land on are those `Ready` for 10 minutes and not cordoned that satisfy its `nodeSelector` and required node affinity and whose `NoSchedule` and `NoExecute` taints it tolerates, read from the workload's pods, or from its pod template while it has none, that have left what the pod requests of every other resource (a GPU, huge pages, ephemeral storage), and from which the pod's volumes can be used; one node bounds both CPU and memory, with what it has left once its DaemonSet and static pods are served, less 1%. With no such node, nothing is fitted. A container the Policy does not size counts with the request it declares, or with its limit when it declares no request. `Disabled` leaves requests as computed. A DaemonSet is never fitted this way: each of its [variants](#specrightsizingdaemonsetsizing) is fitted to the nodes of its own size, and its value over all nodes is left as computed. |

See [Node fit](../concepts/recommendation-pipeline.md#node-fit) for how the
capacity is read and what the fit leaves alone.

### `spec.rightSizing.daemonSetSizing`

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `daemonSetSizing` | `PerNodeSize` \| `AllNodes` | `PerNodeSize` | `PerNodeSize` computes for each DaemonSet, beside its Recommendation over all its nodes, one variant per node size (a node's CPU cores and its memory to the nearest GiB), from the usage and the OOM kills of its pods on nodes of that size, stores them in the WorkloadRecommendation's `status.variants`, and injects and resizes each pod with the variant of its own node's size, or with the Recommendation over all nodes while that size has none. A size's variant holds values once the DaemonSet has had data for the size for 4 hours, or for the longer of the `cpu` and `memory` windows when that is shorter, and never sooner than 10 minutes. `AllNodes` computes, stores and applies the Recommendation over all nodes alone, and removes the variants its DaemonSets hold. Other kinds are unaffected. |

See [DaemonSets and node sizes](../concepts/recommendation-pipeline.md#variants)
for what a variant is computed from, when a size is trusted, which one a pod
gets and how long a size with no node left is kept. The variants need two kube-state-metrics
series, listed in the [prerequisites](../getting-started/prerequisites.md#prometheus);
without them a DaemonSet has none under either value.

### `spec.rightSizing.keepIntegerCPU`

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `keepIntegerCPU` | bool | `false` | When `true`, the CPU request of every container that declares a whole number of CPUs, at least 1, as both its CPU request and its CPU limit is rounded up to the next integer CPU. Where rounding up would pass `maxAllowed`, what the node the pod is [fitted](#specrightsizingnodefit) to holds, or the `max` of a LimitRange in the namespace, it is rounded down instead, never below what the container uses (what its signals read, before headroom), 1 CPU, `minAllowed` or a LimitRange's `min`; when no integer CPU is left between them, the request stays as computed, unrounded. Among the nodes that hold the pod, the node fit picks one with room for the rounding. Requires `cpu.limits.equalsToRequest` or `cpu.limits.keepLimitRequestRatio` (enforced by CRD validation), so the CPU limit equals the rounded request. |

For nodes whose kubelet runs the static CPU manager policy, which gives a container exclusive cores only in a Guaranteed pod and only for an integer CPU request equal to its limit. Two things the CRD cannot check are left to the Policy's author:

- **The pod must stay Guaranteed.** Every container needs a memory limit equal to its memory request as well: set `memory.limits.equalsToRequest` or `memory.limits.keepLimitRequestRatio` too.
- **The container must declare both.** A container with a fractional CPU request (`1500m`), a request below its limit, or a CPU limit and no CPU request is left as computed.

Other containers of the same Policy, and memory, are not rounded. See [Integer CPU](../concepts/recommendation-pipeline.md#integer-cpu) for the bounds and the trace, and the [guide](../guides/deployments.md#pods-with-exclusive-cpus) for a complete Policy.

### `spec.rightSizing.excludeInitContainers`

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `excludeInitContainers` | bool | `false` | When `true`, init containers (including restartable sidecar init containers) are skipped for any workload this policy targets. By default, init containers are recommended and resized like regular containers. |

Init containers are treated uniformly with regular containers by default —
both classic (one-shot) and sidecar (`restartPolicy: Always`) init containers
get a recommendation, and webhook injection updates their requests/limits at
pod creation. The controller recycles pods only when a regular container or
sidecar init container drifts from the recommendation; classic init containers
have already exited when the pod is `Running`, so their drift is picked up on
next pod creation rather than triggering an immediate recycle.

### `spec.rightSizing.recommendOnly`

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `recommendOnly` | bool | `false` | When `true`, this policy runs in dry-run: recommendations are still computed, exported as metrics and cached as `WorkloadRecommendation` objects, but the controller never recycles or resizes pods and the webhook never injects resources. ORed with the global `--recommend-only` flag — the flag is a master switch, so an explicit `false` here cannot override it. |

Use this to onboard one team's workloads in dry-run while other policies
actively right-size. Inspect the resulting recommendations with
`kubectl get wlrec -A` before flipping the field to `false`.

### `spec.rightSizing.resourcesConfigs`

Configures recommendations for CPU and memory independently.

#### `cpu` / `memory`

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `window` | string | `168h` | Historical lookback window for the percentile query (e.g. `96h`, `14d`). Must be a Prometheus duration: `^([0-9]+(m\|h\|d\|w\|y))+$`. The surge is never read over longer than it. |

#### `cpu.requests` / `memory.requests`

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `percentile` | int32 | `95` | Percentile of usage to use as the recommendation. Range `1`–`100`. `100` resolves to the maximum sample over the window — useful for memory when you never want to undershoot the observed peak. |
| `surgeHold` | string | `24h` | How long the request keeps a level the busiest replica held, once read: the [surge](../concepts/recommendation-pipeline.md#surge), which sets the request when it is above the percentile. Whole minutes or hours (`^(0\|[1-9][0-9]*(m\|h))$`, at most 7 characters): `"0"` turns the surge off for the resource, anything else must be at least `5m`. A hold longer than the resource's `window` is read as the window. A resource the workload's autoscaler targets on `averageUtilization` has no surge, whatever is set. |
| `headroom` | int32 | `0` | Safety buffer added on top of the higher of the percentile and the surge, as a percentage. Range `0`–`100` (`20` = ×1.2). |
| `keepRequest` | bool | `false` | When `true`, the request is not changed. Cannot be combined with `headroom`, `percentile`, `minAllowed`, `maxAllowed`, or `surgeHold` (those have no effect when the request is kept; rejected by CRD validation). |
| `minAllowed` | Quantity | — | Floor value for the computed request. Must be `<= maxAllowed` if both are set. The `max` of a [LimitRange](../concepts/recommendation-pipeline.md#limitranges) in the workload's namespace wins over it. |
| `maxAllowed` | Quantity | — | Cap value for the computed request. Must be `>= minAllowed` if both are set. The `min` of a [LimitRange](../concepts/recommendation-pipeline.md#limitranges) in the workload's namespace wins over it, and so does the request a kept limit needs under the LimitRange's `maxLimitRequestRatio`. |

#### `cpu.limits` / `memory.limits`

At most one of the following strategies may be set (enforced by CRD validation). If none is set, the existing limit is kept, as with `keepLimit`.

| Field | Type | Description |
|-------|------|-------------|
| `keepLimit` | bool | Keep the existing limit, unless it is below the new request: then it is raised to the request |
| `keepLimitRequestRatio` | bool | Preserve the current limit-to-request ratio (e.g. if limit was 2× request, it stays 2× the new request). A container without a request or a limit has no ratio and keeps its limit, or keeps having none |
| `equalsToRequest` | bool | Set the limit equal to the new request (Guaranteed QoS) |
| `noLimit` | bool | Remove the limit entirely. Where a [LimitRange](../concepts/recommendation-pipeline.md#limitranges) in the workload's namespace sets a `max` or a `maxLimitRequestRatio` for the resource, or defaults a limit, the limit cannot be removed: it is set to the most permissive value the namespace admits instead |
| `requestsLimitsRatio` | float64 | Set limit = request × ratio (e.g. `1.5` sets limit to 150% of request). Must be `>= 1`. |

One more field sits beside the strategy:

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `whenCapped` | string | `Raise` | What a container [capped](../concepts/recommendation-pipeline.md#capped) at its limit of the resource gets: one whose CPU usage is at 95% of the limit or more in 4 of the last 5 minutes, or whose working set is at 90% of its memory limit or more. `Raise` lifts the limit to at least 1.2 times the highest limit the container was capped at in the last 24 h, never contributing more than twice what it starts from: a limit the container keeps stops at twice the one it declares, and a limit derived from the request is bounded by `requests.maxAllowed`. `Ignore` leaves the limit to the strategy. |

How `Raise` gets the limit there depends on the strategy: a limit the container keeps (`keepLimit`, or `keepLimitRequestRatio` with no ratio to keep) is raised alone, the request left to usage; a limit derived from the request (`equalsToRequest`, `requestsLimitsRatio`, `keepLimitRequestRatio`) is raised through the request, which is floored at the target divided by the ratio; under `noLimit` there is nothing to raise. A container throttled below its limit is not capped, and a resource whose `keepRequest` is set is not sized at all. The raise ends 24 h after the container was last capped.

Whatever the strategy, a limit never ends below the request: the API server rejects such a pod and such a resize, so a kept limit the new request outgrows (a surge, an OOM floor, headroom, `minAllowed` or autoscaler coordination can each push it there) is raised to the request. The request is never lowered to fit the limit. The `WorkloadRecommendation`'s trace records the raise as its `guard` stage. The webhook and the in-place resize hold the same line when they write a container: when the limit it would end up with is below its request — a limit kept from a pod whose running limit differs from its template, or a limit decrease applied while the [downsize threshold](#downsize-threshold) withholds the request's — they raise that limit to the request.

Whatever the strategy too, the request and the limit stay within the LimitRanges of the workload's namespace, which the API server enforces on every pod and every resize: a derived limit above the namespace's `max` or `maxLimitRequestRatio` is lowered, a kept limit above the `max` is set to the `max`, and the request rises to meet a kept limit the ratio applies to. In a namespace whose LimitRanges default different limits, a container that declares none has the lowest of them set explicitly, even under `keepLimit`, so its pods do not depend on which default the API server applies. The trace records each as a `limitRange` stage. See [LimitRanges](../concepts/recommendation-pipeline.md#limitranges).

A change to a container's limits alone, its requests already matching within the [downsize](#downsize-threshold) and [upsize](#upsize-threshold) thresholds, never evicts a pod: it is resized in place where the cluster supports it, and otherwise waits for the pod's replacement, which the webhook gives the new limits. Such a pod is not counted as drift. A limit raised because the request rose is part of that request change. See [Changes that never evict a pod](../concepts/in-place-updates.md#changes-that-never-evict-a-pod).

#### `cpu.downsizeThreshold` / `memory.downsizeThreshold` {#downsize-threshold}

Suppresses pod recycling for resource **decreases** that are too small to be
worth the disruption. A decrease, of a request or a limit, is applied only when
it meets or exceeds `max(percent% × current, minDecrease)`. Increases have
their own rule, the [upsize threshold](#upsize-threshold).

| Field | Type | Default | Description |
| --- | --- | --- | --- |
| `percent` | int32 | `5` | Minimum decrease as a percentage of the current value. Range `0`–`100`. |
| `minDecrease` | Quantity | `10m` (CPU) / `15Mi` (memory) | Minimum decrease as an absolute quantity. Dominates the band at small workload sizes, so tiny pods are not recycled to reclaim a few millicores / MiB. |

Set both `percent: 0` and `minDecrease: "0"` to disable suppression for that
resource (every decrease is applied).

The threshold gates only the controller's recycling of **running** pods. The
admission webhook always injects the exact recommendation at pod creation — a
new pod has nothing to disrupt. A pod whose requests are within the threshold
and whose limits alone differ is not evicted either; see above.

#### `cpu.upsizeThreshold` / `memory.upsizeThreshold` {#upsize-threshold}

Keeps a pod from being **evicted** for a request **increase** too small to be
worth the disruption. A pod is evicted for an increase only when it meets or
exceeds `max(percent% × current request, minIncrease)` on at least one request
of one of its containers; the replacement then gets the whole recommendation.

| Field | Type | Default | Description |
| --- | --- | --- | --- |
| `percent` | int32 | `5` | Minimum increase as a percentage of the current request. Range `0`–`100`. |
| `minIncrease` | Quantity | `10m` (CPU) / `15Mi` (memory) | Minimum increase as an absolute quantity. Dominates the band at small workload sizes, so tiny pods are not evicted for a few millicores / MiB. |

Set both `percent: 0` and `minIncrease: "0"` to evict for every increase of
that resource.

The threshold gates evictions alone. A pod that can be resized in place gets
every increase, however small, since a resize disrupts nothing; so on a cluster
with in-place resize (Kubernetes 1.33 and later) it only matters for a pod that
is not Running, or whose resize is rejected or cannot be enacted by the kubelet.
A pod left below the recommendation by less than the threshold is not counted
as drift, and waits for its replacement, which the webhook gives the exact
recommendation. See
[Changes that never evict a pod](../concepts/in-place-updates.md#changes-that-never-evict-a-pod).

---

## Status

The controller writes a single `Ready` condition to `status.conditions`.

```yaml
status:
  conditions:
    - type: Ready
      status: "True"
      reason: ReconciliationSucceeded
      message: All 3 workloads have been processed.
      lastTransitionTime: "2024-01-01T00:00:00Z"
```

Every count in the message is a count of workload identities: workloads
grouped under a shared `k8s.sustain.io/owner-name` count once, together, and
so does each departed identity whose retained recommendation the cycle
recomputed. An identity counts as processed when the cycle worked on at
least one of its workloads, and as failed when at least one of them failed.

These four reasons are the complete set the controller writes to
`Policy.status.conditions`:

| Reason | Status | Meaning |
|--------|--------|---------|
| `ReconciliationSucceeded` | True | Every matching workload was processed, and no workload identity is Blocked |
| `PartialFailure` | False | Some workloads failed this cycle and/or some workload identities are Blocked (including those whose workloads this cycle skipped in retry backoff); see `message`, which names only what actually happened |
| `InvalidTimeZone` | False | The time zone of [`update.maintenance`](#specrightsizingupdatemaintenance) does not exist. No running pod is resized or evicted; recommendations are still computed, stored and given to new pods. It is reported in place of `PartialFailure` |
| `ListFailed` | False | The cycle could not even build its work list — listing the matching workloads failed, or listing the policy's `WorkloadRecommendation` objects did. No workload was processed. The next cycle runs at the earliest retry an earlier cycle scheduled, but no sooner than 30s: a retry already due cannot run until a cycle lists again. It never waits longer than `--reconcile-interval` |

A workload fails when its Prometheus inputs cannot be read, when evicting or
resizing its pods fails, or when it is left alone because its identity's
recommendation could not be stored for the webhook (its
`WorkloadRecommendation` could not be claimed, or the write was rejected).
Every such failure counts once toward `PartialFailure` and leaves the identity
[Blocked](../reference/metrics.md#drift-retry-autoscaler) until a later
cycle succeeds, whether the error is transient or permanent:

- A **transient** error (Prometheus errors and timeouts, API 5xx, 404 Not
  Found, 409 Conflict and 429) is retried with exponential backoff, 30s
  doubling with each consecutive transient failure up to 5 minutes (a
  permanent error in between starts it over). Each attempt records a
  `ReconciliationRetryScheduled` Warning event on the workload object naming
  the step that failed and its error; Kubernetes counts attempts that follow
  one another closely on one Event (`series.count`), under the message of the
  first. The policy's next cycle is scheduled for the retry when it comes
  before `--reconcile-interval`.
- A **permanent** error (an API rejection such as 403, 401 or Invalid, e.g.
  missing RBAC on `pods/eviction`, or a workload the controller refuses to
  apply to: one without a UID or a valid selector) records one `ReconciliationFailed`
  Warning event on the workload object when the workload enters the failure,
  and is retried on every cycle without backoff, so fixing its cause takes
  effect at the next cycle.

---

## RBAC

`Policy` is a cluster-scoped resource. Users who create or modify policies need:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: policy-admin
rules:
  - apiGroups: [k8s.sustain.io]
    resources: [policies]
    verbs: [get, list, watch, create, update, patch, delete]
```
