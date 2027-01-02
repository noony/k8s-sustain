# Update Modes

Each workload kind in a `Policy` is configured with one of two update modes. You can mix modes across workload kinds within the same policy.

## OnCreate

Resources are injected by the **admission webhook** at pod creation time, before the pod is scheduled.

```yaml
spec:
  rightSizing:
    update:
      types:
        deployment: OnCreate
```

**Behaviour:**

- The webhook intercepts every `Pod CREATE` request for pods opted into the policy — through the pod template, the workload or its Namespace (see [resolution order](../reference/annotation.md#resolution-order))
- The latest recommendation is always injected — the webhook overrides whatever the pod template currently specifies
- Existing running pods are **not** affected — only newly created pods receive the recommendation
- If the webhook is unavailable, the pod is admitted without resource injection (`failurePolicy: Ignore`)
- The controller still computes a recommendation for `OnCreate` workloads on its regular reconcile cycle and caches it in a `WorkloadRecommendation` object — this keeps the workload visible on the dashboard and is what the webhook injects at admission (the webhook has no other source of recommendations), but the controller **never** recycles, resizes, or otherwise mutates the workload in this mode
- The dashboard reports pods still waiting for a rollout to pick up a request change as drift (stale pods); pods whose limits alone differ, or whose requests would rise by less than the [upsize threshold](#downsize-and-upsize-thresholds), are not drift

**Best for:**

- Workloads where you want a clean initial resource profile without disrupting running pods
- CronJob pods that are ephemeral and recreated on every run
- Environments where you cannot tolerate rolling restarts

**Limitation:** Existing pods retain their current (possibly over-provisioned) resources until they are naturally restarted (deployment update, node drain, etc.).

---

## Ongoing

Resources are updated by the **controller** on a recurring interval. Additionally, the **admission webhook** injects the latest recommendation at pod creation time so that new pods start with correct resources immediately, without waiting for the controller to reconcile.

```yaml
spec:
  rightSizing:
    update:
      types:
        deployment: Ongoing
```

**At pod creation (webhook):**

- As in OnCreate mode, the webhook injects the latest recommendation over whatever the template specifies, so new pods never start with stale resources and never wait for the controller's first resize

`cronJob`, `job` and `pod` never take the eviction path: their running pods are resized in place or not at all — see [Kinds that are never evicted](in-place-updates.md#kinds-that-are-never-evicted).

**Ongoing reconciliation (controller) on clusters without in-place update support (k8s < 1.33):**

1. Each non-terminal pod (Running or Pending) with stale resources is evicted via the Eviction API, one at a time (see [Eviction safeguards](#eviction-safeguards)). A pod is stale when a request differs from the recommendation by more than the [thresholds](#downsize-and-upsize-thresholds) tolerate; a pod whose limits alone differ, or whose requests rise by less than the upsize threshold, is never evicted and keeps what it runs until it is replaced (see [Changes that never evict a pod](in-place-updates.md#changes-that-never-evict-a-pod)). Evicting Pending pods unblocks workloads stuck unschedulable because their original request was too large.
2. The workload controller (Deployment/StatefulSet/DaemonSet) creates replacement pods
3. The webhook injects the latest recommendations into the new pods at creation time
4. PodDisruptionBudgets are respected — pods blocked by a PDB are skipped and retried on the next reconcile cycle
5. A workload's last Ready pod is not evicted unless the policy sets `eviction.lastReadyPod: Evict` (see [Eviction safeguards](#eviction-safeguards)): a single-replica workload keeps its pod, shows as Drifted, and gets the recommendation when the pod is replaced for another reason

**Ongoing reconciliation (controller) on clusters with in-place update support (k8s ≥ 1.33):**

1. Controller resizes each running, non-terminating pod through the `pods/resize` subresource, for every increase, however small: the upsize threshold gates evictions alone. A stale Pending pod cannot be resized, so it is evicted as on older clusters
2. The kubelet applies the new resources, without restarting the container unless its `resizePolicy` requires it
3. If the kubelet reports `Infeasible` or `Error`, or the API server rejects the resize as invalid, the pod is evicted as a fallback, unless the resize is [one a pod is never evicted for](in-place-updates.md#changes-that-never-evict-a-pod): limits alone, or a request increase below the upsize threshold
4. A resize the kubelet reports `Deferred` (the node has no room for it yet) is left to the kubelet. When it raises a request by at least the upsize threshold and has waited longer than `--resize-deferred-timeout` (default 5m), the pod is evicted as a fallback too, so its replacement can be scheduled on a node with room
5. Until the kubelet enacts a staged resize of a request, a raise below the upsize threshold excepted, the pod still counts stale and the workload shows as Drifted
6. Every one of those fallback evictions is withheld when it would take the workload's last Ready pod, unless the policy sets `eviction.lastReadyPod: Evict` (see [Eviction safeguards](#eviction-safeguards)); the pod stays stale

See [In-Place Updates](in-place-updates.md) for details.

**Best for:**

- Long-running workloads that accumulate meaningful usage history
- Situations where you want resources to track actual usage over time
- Clusters with in-place update support (zero-disruption updates, k8s ≥ 1.33)

The controller never patches workload templates (Deployment, StatefulSet, CronJob, …), so GitOps tools see no drift — see [Verifying applied resources](#verifying-applied-resources).

---

## Choosing a mode

| Scenario | Recommended mode |
|----------|-----------------|
| New cluster, no baseline yet | `OnCreate` — sets a sensible default at creation |
| Existing workloads, must avoid downtime | `OnCreate` — only affects future pods |
| Existing workloads, k8s ≥ 1.33 | `Ongoing` — in-place updates, zero restarts |
| Single-replica workloads, k8s ≥ 1.33 | `Ongoing` — resized in place; when a resize falls back to eviction, the only Ready pod is kept and the workload shows as Drifted |
| Single-replica workloads, k8s < 1.33 | `Ongoing` keeps the only Ready pod: the workload shows as Drifted and is right-sized when the pod is replaced for another reason (rollout, node drain). Set `eviction.lastReadyPod: Evict` to accept the downtime of an eviction, or use `OnCreate` |
| Workloads that may be restarted at some hours only | `Ongoing` with [maintenance windows](#maintenance-windows): evictions and container restarts wait for a window |
| CronJob pods (ephemeral per-run) | `OnCreate` — each run gets fresh recommendations |
| Long-running standalone Jobs (k8s ≥ 1.35) | `Ongoing` — resizes the running pod in place mid-run |
| Short-lived standalone Jobs | `OnCreate` — pods finish before a reconcile would touch them |
| Long-running bare pods (k8s ≥ 1.35, see [Version matrix](in-place-updates.md#version-matrix)) | `Ongoing` — resizes the running pod in place; never evicted |
| Short-lived bare pods, or tasks that cannot tolerate a container restart | `OnCreate` — inject at admission only |
| StatefulSets with persistent state | `Ongoing` + k8s ≥ 1.33, or `OnCreate` |
| DaemonSets | `Ongoing` (rolling update is DaemonSet's normal behaviour) |
| Argo Rollouts | `Ongoing` or `OnCreate` — works like Deployments with canary/blue-green strategies |

---

## Downsize and upsize thresholds

A recommendation is a percentile over days of usage: it moves by a few millicores or mebibytes between reconciles, up as often as down. To avoid churning pods over that noise, two thresholds per resource decide which changes are worth disturbing a running pod for. Each is `max(percent% of the current value, minimum)`, with the same defaults: 5%, and at least 10m for CPU or 15Mi for memory.

- **Downsize threshold** (`resourcesConfigs.<cpu|memory>.downsizeThreshold`: `percent`, `minDecrease`). A decrease below it is not applied at all: the pod is neither resized nor evicted for it. The check is per container and per value (request and limit).
- **Upsize threshold** (`resourcesConfigs.<cpu|memory>.upsizeThreshold`: `percent`, `minIncrease`). A request increase below it never evicts a pod. A pod that can be resized in place still gets the increase, since a resize disrupts nothing. One that cannot (a cluster below 1.33, a pod not Running, a resize the API server rejects or the kubelet cannot enact) keeps its request until it is replaced. An increase at or above the threshold on any request of any container is acted on as before, with everything else the recommendation changes on the pod: resized in place, or evicted where that fails.
- A change to limits alone, increase or decrease, never evicts a pod either: it is resized in place or waits for the pod's replacement (see [Changes that never evict a pod](in-place-updates.md#changes-that-never-evict-a-pod)).
- A pod that either threshold leaves alone is not stale, and does not make the workload Drifted. [`k8s_sustain_recycle_suppressed_total`](../reference/metrics.md#drift-retry-autoscaler) counts those pods, by `direction`.
- Setting both `percent` and the minimum of a threshold to `0` turns it off: every decrease is acted on, or every increase may evict.
- The thresholds only gate resizing and eviction of running pods; new pods still receive the exact recommendation from the webhook.

See the Policy reference: [`downsizeThreshold`](../reference/policy.md#downsize-threshold), [`upsizeThreshold`](../reference/policy.md#upsize-threshold).

---

## Eviction safeguards

Whenever the controller evicts a pod — on k8s < 1.33, or on newer clusters as the fallback for a failed in-place resize or for a pod not Running yet — it applies these guards:

- **Maintenance windows.** When the policy sets `update.maintenance`, no pod is evicted unless an open window allows `Everything`. This is checked before every other guard. See [Maintenance windows](#maintenance-windows).
- **Ownership check.** Pods are listed by the workload's selector and then kept only when their controller ownerRef chain resolves to the target workload's UID (directly for StatefulSet/DaemonSet/Job, via the ReplicaSet for Deployment/Argo Rollout). A bystander pod that merely shares the labels is never touched. The same check gates in-place resizes.
- **PodDisruptionBudgets.** Evictions go through the Eviction API; a PDB-blocked pod is skipped and retried next reconcile.
- **`safe-to-evict` annotation.** Pods annotated `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` are never evicted. Set `spec.rightSizing.update.eviction.ignoreAutoscalerSafeToEvictAnnotations: true` to evict them anyway. In-place resizes are not gated by it.
- **Last Ready pod.** An eviction that would leave the workload with no Ready pod is withheld: the pod is Ready and no other live pod of the workload is. That covers the pod of a single-replica workload, and the one Ready pod of a larger workload whose other pods are not Ready. A pod that is not Ready is always evictable, since it serves nothing. The rule is checked at each eviction against the workload's own pods as they are at that moment, a terminating pod not counting as Ready: once the replacement of another pod is Ready, the pod that was kept is evicted in the same reconcile, if it still needs it as the wait left it. A pod that is kept stays stale, so the workload is Drifted, not Blocked: nothing failed. It gets the recommendation from an in-place resize, or when it is replaced for another reason (a rollout, a node drain). The controller logs the pods it kept at `info`, which the chart's default `controller.logLevel: error` hides, and emits no event: the Drifted workload is what shows it. PodDisruptionBudgets are not read for this rule: one that would allow the disruption does not lift it. Set `spec.rightSizing.update.eviction.lastReadyPod: Evict` to evict the pod anyway, accepting that the workload serves nothing until the replacement is Ready. For a DaemonSet the rule counts Ready pods across all nodes, so it holds only for the last Ready pod of the whole DaemonSet; the gap on one node while its pod is replaced is inherent to the kind.
- **Room in the quota.** An eviction whose replacement the namespace's ResourceQuotas have no room for is withheld, so the workload does not lose a pod the API server would refuse to replace. See [Changes the quota has no room for](#changes-the-quota-has-no-room-for).
- **One pod at a time.** After each eviction the controller waits until the evicted pod is gone, the workload has the pods it wants again, and none of them is Pending or not Ready, before evicting the next. The wait is for the replacement of the pod it evicted: a pod that was already not Ready before the eviction and still runs its old resources does not hold it, and is evicted in its turn. The pods it wants are read from the workload at each check (`spec.replicas`, or `status.desiredNumberScheduled` for a DaemonSet), so a scale-down during the wait does not hold it up. The remaining pods are read again after the wait, so one that no longer needs it, for instance because the kubelet enacted its deferred resize meanwhile, is not evicted. The wait lasts up to `--recycle-replacement-timeout` (default 5m). On timeout, or if a pod running the recommendation, as a replacement does, enters `CrashLoopBackOff` meanwhile, the loop stops and the workload is Blocked, with the cause in its Warning event: the replacement was not created (the API server rejected it, for instance on an admission policy), or it is not Ready.
- **Healthy replacements first.** Before evicting anything, each reconcile checks that the pods already running the recommendation are healthy and that the workload is not missing pods. It evicts nothing while a pod already running the recommendation is in `CrashLoopBackOff`: the workload is Blocked until the pod recovers or the recommendation changes. It evicts nothing while such a pod is not Ready, whatever keeps it from being Ready: it cannot be scheduled, it cannot pull its image, its containers are not created, its readiness probe fails. For the first `--recycle-replacement-timeout` the controller only waits, since the pod may still be starting or a node autoscaler may be adding a node, and past it the workload is Blocked until the pod is Ready or gone. The time is counted from when the pod stopped being Ready, or from its creation when it never was. And it evicts nothing while the workload has fewer live pods than it wants. If one of its own pods is still terminating (a rolling update, a restart, a node drain), that pod is on its way to being replaced and the controller only waits. If none is, no replacement is being created and the workload is Blocked at once, so a reconcile that lands between a scale-up and the creation of the new pod reports it once, and the next one clears it. A recommendation whose replacements crash, never turn Ready or are rejected therefore costs the workload one pod, not one per reconcile. A pod still on its old resources that crash-loops, cannot be scheduled or is not Ready halts nothing — the new values may be its fix — and neither does one whose spec carries the recommendation while the kubelet has deferred or failed the resize. In-place resizes are not held back, since a resize replaces no pod. Blocked is reported by `k8s_sustain_workload_retry_state` (see [Metrics](../reference/metrics.md#drift-retry-autoscaler)), and only when the reconcile had a pod to evict.
- **Pods on a node that is not Ready.** A pod bound to a node whose `Ready` condition is not `True`, or to a node that no longer exists, says nothing about the recommendation: what it shows is the node's doing. When such a pod already runs the recommendation, it does not hold back evictions, whether it is not Ready or in `CrashLoopBackOff`, and it is not waited for after an eviction. One broken node therefore does not stop a recommendation from reaching the other pods of a large DaemonSet. The pod itself is not evicted: no kubelet is there to end it, so it keeps what it runs, and stays stale if it was, until its node is Ready again or the pod is gone. A cordoned node is not a broken one, and neither is a node the controller failed to read: their pods count like any other, as does a pod not bound to a node yet. The check on missing pods is unchanged: a workload short of a pod while one of its pods is terminating on such a node is still waited for. PodDisruptionBudgets apply to every eviction as before.
- **StatefulSet ordering.** StatefulSet pods are evicted in descending ordinal order (`web-2 → web-1 → web-0`); other kinds in name order.

CronJob, Job and bare-pod pods are never evicted — see [Kinds that are never evicted](in-place-updates.md#kinds-that-are-never-evicted). More detail on the wait is in [Eviction fallback](in-place-updates.md#eviction-fallback).

---

## Maintenance windows

By default the controller applies a recommendation to running pods at any time. `spec.rightSizing.update.maintenance` restricts that to windows of the week, and each window says what it allows:

```yaml
spec:
  rightSizing:
    update:
      maintenance:
        timeZone: Europe/Paris
        windows:
          - days: [Mon, Tue, Wed, Thu, Fri]
            start: "22:00"
            duration: 8h
            allow: Everything
          - days: [Mon, Tue, Wed, Thu, Fri]
            start: "06:00"
            duration: 16h
            allow: IncreaseInPlace
```

Here everything is applied on weeknights, only increases that restart nothing during the day, and nothing from Saturday 06:00 to Monday 06:00.

| Change to a running pod | `Everything` | `ResizeInPlace` | `IncreaseInPlace` | No window open |
|---|---|---|---|---|
| Eviction | applied | withheld | withheld | withheld |
| In-place resize that restarts a container | applied | withheld | withheld | withheld |
| In-place increase, no restart | applied | applied | applied | withheld |
| In-place decrease, no restart | applied | applied | withheld | withheld |

- **Outside every window nothing is applied to a running pod.** When several windows are open, the one that allows the most wins.
- **An in-place resize restarts a container** when the container's `resizePolicy` says `RestartContainer` for a resource the resize changes. That resource then waits, its request and its limit, while the container's other resource is still resized.
- **Under `IncreaseInPlace`**, each request or limit that would fall, and each limit that would be set where there was none or removed, stays as it is. What rises on the same container is applied. When the kubelet could not enact an earlier increase, lowering it to a value still above what the container runs counts as an increase.
- **New pods are not concerned.** A pod created at any time gets the recommendation from the webhook: it is starting anyway.
- **The recommendation is still computed and stored** on every reconcile.
- **There is no exception.** A pod that was OOM-killed waits for a window that allows its memory increase, like any other.

!!! warning "A rise is not answered outside every window"
    With no window open, a pod whose usage rises above its request, whose container is capped at its limit, or that was OOM-killed keeps what it runs. To keep that answer at all hours, add a window that is always open and allows only increases:

    ```yaml
    - start: "00:00"
      duration: 24h
      allow: IncreaseInPlace
    ```

A change that waits for a window is **withheld**, not failed: the workload is Drifted when a request differs, and not Blocked, the policy stays `Ready` and no event is emitted. `k8s_sustain_workload_withheld_pods{reason="maintenance"}` counts the pods, and the dashboard shows the reason next to the drift.

The next reconcile starts no later than the moment the windows allow more than just before. What is allowed is checked again before each change: when a window closes during a reconcile, the wait for the replacement of a pod already evicted runs to its end, and no other pod is evicted. A workload with many pods can therefore need several windows.

On a cluster without in-place resize every change to a running pod is an eviction, so only windows that allow `Everything` have an effect there.

See the [Policy reference](../reference/policy.md#specrightsizingupdatemaintenance) for the fields.

---

## Changes the quota has no room for

The API server refuses a pod, or a resize, that would take its namespace past a ResourceQuota. Before it changes a pod, the controller asks the same question of the namespace's quotas, for CPU and memory requests and limits, counting only the quotas whose [scopes](https://kubernetes.io/docs/concepts/policy/resource-quotas/#quota-scopes) select the pod:

- **An in-place resize** needs room for what it adds. One that only lowers a pod's resources always fits. A resize without room is not submitted, and the pod is not evicted instead.
- **An eviction** needs room for the replacement with the recommendation, once the evicted pod is gone. The replacement can be created while the evicted pod is still counted: a Deployment or an Argo Rollout creates it while that pod is terminating, and the quota's usage is lowered a moment after a pod is gone. So the eviction is also withheld when, with the evicted pod still counted, the quota has room for the pod as its template declares it but not with the recommendation: the replacement would start on its template and be evicted again.
- **A new pod** is given the recommendation only when the quotas have room for it. Otherwise the webhook admits it on the resources its template declares.

The CPU and the memory of a pod go together: a CPU request that fits is not applied without the memory request that does not. In place, the sidecars of a pod are resized apart from its other containers, so one can be applied while the other waits.

Such a change is **withheld**, not failed. The pod stays on its current resources, the workload is Drifted and not Blocked, the policy stays `Ready`, and no event is emitted. The recommendation itself is not lowered: it keeps saying what the workload needs. The change is applied by a later reconcile once the quota is raised, or once other pods leave room. Quotas that cannot be read hold nothing back.

`k8s_sustain_workload_withheld_pods{reason="quota"}` counts the pods that wait, the dashboard shows the reason next to the workload's drift, and the controller and the webhook log the quota's name at `info`:

```bash
kubectl describe resourcequota -n <namespace>
```

---

## Verifying applied resources

The workload's pod template never changes, so `kubectl get deployment -o yaml` keeps showing the original resources. Check the recommendation and the pods instead:

```bash
# cached recommendation (what the webhook injects and the controller applies)
kubectl get wlrec -n <namespace>
kubectl get wlrec <kind>-<name> -n <namespace> -o yaml

# resources on the running pods
kubectl get pods -n <namespace> -l <workload-selector> \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.spec.containers[*].resources}{"\n"}{end}'
```

The workload also gets a `ResourcesUpdated` event whenever the controller resizes or evicts at least one of its pods (`kubectl describe`): one saying its pods were resized in place, another saying pods were evicted, each naming the containers whose resources changed. A pod that keeps its old resources may have a change withheld: [`k8s_sustain_workload_withheld_pods`](../reference/metrics.md#k8s_sustain_workload_withheld_pods) says how many pods wait, and for what.

---

## Recommend-only mode

Recommend-only is a dry-run that works independently of `OnCreate` or `Ongoing`, at two scopes:

- **Globally**, with `--recommend-only` (Helm `recommendOnly: true`, which sets it on the controller and the webhook). This is a master switch: every policy is dry-run regardless of its own field.
- **Per policy**, with `spec.rightSizing.recommendOnly: true` — useful to onboard one policy while others actively apply.

In this mode:

- The controller still reconciles, computes and caches recommendations in `WorkloadRecommendation` objects, but **never resizes or evicts pods**
- The webhook still resolves pods and reads the cache, but **never injects resources**: every pod is admitted unmutated
- The controller logs each recommendation at `info` level — the chart's default `controller.logLevel: error` hides these, so read `kubectl get wlrec` or the dashboard instead, or raise the log level

---

## Mixing modes

A single policy can use different modes for different workload kinds:

```yaml
spec:
  rightSizing:
    update:
      types:
        deployment: Ongoing      # controller recycles stale pods; webhook injects resources
        statefulSet: OnCreate    # only inject at pod creation, no disruption
        cronJob: OnCreate        # inject at each job pod creation
        daemonSet: Ongoing       # controller recycles stale pods; webhook injects resources
```
