# In-Place Updates

Kubernetes 1.33 enables in-place pod resize (`InPlacePodVerticalScaling`, beta and on by default) with the `pods/resize` subresource. It changes a pod's requests and limits **without recreating the pod**.

k8s-sustain detects support at startup and picks the code path. Clusters below 1.33 (k8s-sustain itself needs [1.30 or later](../getting-started/prerequisites.md#kubernetes)) fall back to PDB-respecting eviction.

## Version matrix

| k8s version | k8s-sustain behaviour |
|-------------|-----------------------|
| **1.30 – 1.32** | `inPlace=false` → eviction path. Stale pods are evicted via the Eviction API; the webhook injects the recommendation into the replacement. A workload's last Ready pod is kept unless the policy sets `eviction.lastReadyPod: Evict` (see [Eviction safeguards](update-modes.md#eviction-safeguards)). A pod whose limits alone differ, or whose requests rise by less than the upsize threshold, is left alone until it is replaced (see [Changes that never evict a pod](#changes-that-never-evict-a-pod)). CronJob, Job and bare-pod pods are not touched. |
| **1.33+** | `inPlace=true`. All resizes go through `pods/resize`; sidecar (restartable init) containers are resized in a separate call. A stale pod that is not Running yet (Pending) cannot be resized and is evicted instead, except for CronJob, Job and bare-pod pods, and except when its change is [one that never evicts](#changes-that-never-evict-a-pod). A running pod is resized for every increase, however small. |

The gate is the server version alone: the controller compares `major.minor` against 1.33 and does not probe feature gates.

!!! warning "`restartPolicy: Never` / `OnFailure` pods need 1.35"
    Job pods, CronJob runs and most bare pods (Airflow's `KubernetesPodOperator` uses `Never`) run with `restartPolicy: Never` or `OnFailure`. On 1.33 and 1.34 the API server rejects resizing those pods; the rejection is logged per pod and, for these kinds, never escalated to eviction. Full coverage starts at **1.35**.

## How the runtime path is chosen

At controller startup the discovery API is queried for the server version. The result is logged:

```text
INFO  InPlacePodVerticalScaling support  enabled=true   server=v1.33.2
INFO  InPlacePodVerticalScaling support  enabled=false  server=v1.30.5
```

In both modes only pods owned by the target workload are touched — see [Eviction safeguards](update-modes.md#eviction-safeguards).

A bare-pod identity has no owner object or selector: its pods are the members the inventory found — see [Bare pods](#bare-pods).

When `Ongoing` mode is active and `inPlace=true`, a pod that is not Running yet cannot be resized in place. A stale one is evicted through the [eviction fallback](#eviction-fallback) — a pod stuck Pending on an oversized request is exactly what the webhook should re-inject — except for the [kinds that are never evicted](#kinds-that-are-never-evicted), whose Pending pods are left alone, and except a pod whose limits alone differ or whose requests rise by less than the upsize threshold, which [waits for its replacement](#changes-that-never-evict-a-pod). The patcher walks each running pod and:

1. Reads the kubelet's verdict on the resize the pod's spec already carries, from the `PodResizePending` and `PodResizeInProgress` pod conditions, and compares the spec against the current recommendation. The verdict counts whether or not the recommendation has moved since it was given: a recommendation that drifts by a millicore between reconciles must not hide a request the pod never got.
   - **No verdict** — a spec that differs is resized with the new values; a spec already at target needs nothing: the pod runs the recommendation, or the kubelet is enacting it.
   - **A verdict on a staged resize that changes a request** — the pod does not run what its spec says, and what happens depends on the verdict:
     - **`Infeasible`** — the node cannot satisfy the request: the spec carries the target resources but they never landed. The pod is evicted — the spec matching the recommendation must not be mistaken for "already resized" — so the scheduler can place the replacement elsewhere; the webhook injects the new resources into the replacement.
     - **`Error`** (reported on the `PodResizeInProgress` condition, kubelet ≥ 1.34) — the kubelet accepted the resize but failed while actuating it, and does not retry on its own. Same eviction fallback as `Infeasible`, so the pod doesn't run on its old allocation forever while the spec claims the target.
     - Either verdict evicts only when the staged resize lowers a request, or raises one by at least the [upsize threshold](update-modes.md#downsize-and-upsize-thresholds): the resources the kubelet reports it enacted (`status.containerStatuses[].resources`) are compared with the spec, a raise being measured from the enacted request, and a container that reports none counts as a request change. A staged resize of limits alone, or one that raises requests by less than the threshold, leaves the pod running what it runs until it is replaced.
     - **`Deferred`** — the kubelet accepted the resize but the node has no room for it yet (it waits, for instance, for another pod to terminate). A deferred resize that raises a request by at least the upsize threshold is left to the kubelet for `--resize-deferred-timeout` (default 5m), a changed recommendation being submitted meanwhile, then the pod is evicted like an `Infeasible` one. Any other deferred resize is left to the kubelet for as long as it takes. See [Deferred resizes](#deferred-resizes).
     - **The recommendation now asks less** than the staged value for a request the staged resize raised — the new values are submitted instead of evicting, under any of the three verdicts: a lower request may fit where the staged one did not, and the kubelet judges it afresh. A recommendation that asks as much or more cannot fare better than the resize the kubelet already refused or deferred, so it is not submitted: the pod is evicted as above, or keeps waiting for its deadline with the new values submitted meanwhile.
     - Until the kubelet enacts a request, the pod stays stale, through a new resize too (see [Resizes the kubelet has not enacted](#resizes-the-kubelet-has-not-enacted)).
   - **A verdict on a staged resize of limits alone, or of a request increase below the upsize threshold**, or an unrecognized future verdict — a spec that differs is resized with the new values; otherwise the pod is left to the kubelet.
2. Issues `PATCH /api/v1/.../pods/<name>/resize`.
3. An `Invalid` rejection is a *per-pod* validation failure — the subresource being served means the feature is available (the resize would change the pod's QoS class, decrease a memory limit with a `NotRequired` resize policy, …). Only that pod falls back to eviction (the webhook re-injects on the replacement), unless its change is [one that never evicts](#changes-that-never-evict-a-pod): then it keeps what it runs until it is replaced. In-place stays enabled for every other pod.
4. A `NotFound` response means the pod disappeared between listing and patching; it is skipped without error.

Sidecar (restartable init) containers are resized in a **separate** `/resize` call so a sidecar rejection (their resize needs feature gates beyond `InPlacePodVerticalScaling`) cannot block the regular-container resize. Failures on the sidecar call are logged and ignored — new requests will land at next pod creation via webhook injection.

## Resizes the kubelet has not enacted

Once a resize is submitted, the pod's spec shows the new resources whatever the kubelet did with them. What the pod runs is what the kubelet reports it enacted (`status.containerStatuses[].resources`), and that is what the controller reads:

- A pod whose spec already matches the recommendation is still **stale** while the kubelet reports `Deferred`, `Infeasible` or `Error` on a staged resize that changes a request. It counts in `k8s_sustain_workload_stale_pods` and the workload is [Drifted](../guides/dashboard.md#risk-state) until the kubelet enacts the resize or the pod is replaced. That covers a deferred resize still within its deadline, any of the three verdicts on a [kind that is never evicted](#kinds-that-are-never-evicted), and a pod whose fallback eviction is withheld by a PodDisruptionBudget, by `safe-to-evict: "false"`, because it is the workload's last Ready pod, because the namespace's quota has no room for its replacement, because no maintenance window allows it, or by another [eviction safeguard](update-modes.md#eviction-safeguards).
- It stays stale when the controller submits a new resize onto it, because the recommendation moved: what it runs still differs from the recommendation until the kubelet enacts something. A pod with no verdict that is resized in a reconcile counts as fixed for that reconcile.
- A resize the kubelet is enacting, with no verdict, is not stale.
- A staged resize of limits alone, or one that raises requests by less than the upsize threshold, never makes a pod stale (see [Changes that never evict a pod](#changes-that-never-evict-a-pod)).
- Such a pod does not run the recommendation yet, so its health says nothing about the recommendation: if it crash-loops or is not Ready, the controller does not hold back evictions for it (see **Healthy replacements first** in [Eviction safeguards](update-modes.md#eviction-safeguards)).

### Deferred resizes

A request increase the kubelet defers can wait for as long as the node stays full, while the pod keeps running with less than it needs. So a deferred resize that raises a CPU or memory request by at least the [upsize threshold](update-modes.md#downsize-and-upsize-thresholds) has a deadline, `--resize-deferred-timeout` (Helm `controller.resizeDeferredTimeout`, default 5m):

- Past the deadline the pod is treated as `Infeasible`: it is evicted through the [eviction safeguards](update-modes.md#eviction-safeguards), so the scheduler can place its replacement, which the webhook gives the recommendation, on a node with room.
- How long the resize has been deferred is read from the pod, as the `lastTransitionTime` of its `PodResizePending` condition. The controller keeps no state of its own. The kubelet keeps that time for as long as the verdict stays `Deferred`, including when it re-evaluates the resize and when a newer resize is deferred too, so a recommendation that keeps moving does not push the deadline back. It starts again when the verdict changes (`Deferred` to `Infeasible` or back), when the staged resize is withdrawn, and when the kubelet restarts: a kubelet restart delays the eviction by one timeout.
- The deadline is checked once per reconcile, so the effective delay is the timeout rounded up to a reconcile.
- Evicting one pod often settles the others. The eviction, and whatever the scheduler moves to place the replacement, frees room on the node, and the kubelet then enacts the resizes it had deferred on the pods that remain. The controller evicts one pod at a time and, after waiting for the replacement, reads the remaining pods again: one whose resize was enacted meanwhile runs the recommendation and is left alone, and only one that is still deferred past the deadline is evicted in turn.
- A deferred resize that raises no request that far (a decrease, a change to limits alone, an increase below the upsize threshold) is never evicted for: it is left to the kubelet for as long as it takes. So is one in a container whose resources the kubelet does not report, since nothing shows it raises a request.
- Pods of the [kinds that are never evicted](#kinds-that-are-never-evicted) keep waiting past the deadline. They stay stale, so the workload is Drifted.

## Eviction fallback

On clusters below 1.33, and on newer clusters for pods whose in-place resize fails or that are not Running yet, stale pods are evicted. A pod is stale when a request it runs differs from the recommendation beyond the [downsize and upsize thresholds](update-modes.md#downsize-and-upsize-thresholds): its spec differs, or its spec carries a request the kubelet [has not enacted](#resizes-the-kubelet-has-not-enacted); limits alone never make one, nor does a request increase below the upsize threshold. The guards (maintenance windows, ownership check, PDBs, `safe-to-evict`, last Ready pod, room in the quota, one pod at a time, healthy replacements first, pods on a node that is not Ready, StatefulSet ordering) are listed in [Eviction safeguards](update-modes.md#eviction-safeguards).

Whatever led to the eviction (a cluster without in-place resize, a pod not Running, an `Invalid` rejection, an `Infeasible` or `Error` verdict, a `Deferred` increase past its deadline), it is withheld when it would take the workload's last Ready pod, unless the policy sets [`eviction.lastReadyPod: Evict`](../reference/policy.md#specrightsizingupdateeviction). The pod keeps what it runs and stays stale, so the workload is Drifted until the pod is resized in place or replaced for another reason. On a cluster without in-place resize, a single-replica workload is therefore right-sized only when its pod is replaced for another reason, such as a rollout or a node drain.

When the policy sets [maintenance windows](update-modes.md#maintenance-windows), all of these evictions wait for a window that allows `Everything`, a `Deferred` increase past its deadline included.

Details of the wait between evictions:

- The wait ends when the evicted pod is gone, the workload has the pods it wants, and none of its pods is `Pending` or `Running`-but-not-Ready. A pod that was already `Pending` or not Ready before the eviction and still runs its old resources is not waited for: the wait is for the replacement, and that pod is evicted in its turn. So a workload with one Ready pod and several that are not is right-sized in one reconcile: the pods that are not Ready are evicted one after the other, each once the replacement of the one before is Ready, and then the Ready one. A replacement is told from the pod it replaces by UID, so a StatefulSet's, which takes the same name, is waited for like any other. The pods it wants are the smaller of two counts: the live pods it had before the eviction, and its desired count now (`spec.replicas` for a Deployment, StatefulSet or Rollout, `status.desiredNumberScheduled` for a DaemonSet), read again at every check. A replacement the API server rejects never shows up as a pending pod, so the count is what catches it. An HPA that scales the workload down during the wait lowers the desired count, and the wait ends without a replacement.
- The wait times out after `--recycle-replacement-timeout` (Helm `controller.recycleReplacementTimeout`, default 5m), sized to cover a node-autoscaler provisioning a fresh node for the replacement. When it elapses, the loop stops for this reconcile so a stuck workload loses no more pods, and the error says what was missing: the evicted pod is not gone, the replacement was not created, or it is not Ready. The following reconciles evict nothing while the workload is still short of a pod, or its replacement still crash-loops or is not Ready, for whatever reason. A workload short of a pod is Blocked only when none of its pods is terminating: while one is, as during a rolling update or a node drain, the controller waits without reporting anything.
- The wait stops at once when a pod running the recommendation enters `CrashLoopBackOff`. A pod still on its old resources that was crash-looping already does not stop it: it says nothing about the recommendation.
- A pod on a node that is not Ready, or that no longer exists, neither holds the wait nor stops it: a replacement that lands on a node which then breaks is not waited for, and the reconcile goes on to the next pod. See **Pods on a node that is not Ready** in [Eviction safeguards](update-modes.md#eviction-safeguards).
- Only the workload's own pods are counted and watched, by the same ownership check as the eviction itself.
- When the wait ends, the reconcile carries on with the workload's remaining pods as they are then, not as it listed them before the eviction. A pod that no longer needs anything is left alone: the kubelet enacted its deferred resize, or it is gone or terminating. The stale count of the reconcile reads the same pods.
- The workload controller replaces the evicted pod from its unchanged template; the webhook injects the latest recommendation at admission.

## Changes that never evict a pod

Two changes are applied to a running pod only where that disrupts nothing:

- **A change to limits alone.** The pod's requests already match the recommendation, within the [thresholds](update-modes.md#downsize-and-upsize-thresholds), and only its limits differ. A limit does not decide where a pod is scheduled, and restarting a pod for a ceiling it has not hit trades a disruption for nothing yet.
- **A request increase below the upsize threshold.** Every request the recommendation raises on the pod rises by less than `max(percent% of the current request, minIncrease)`, set per resource with [`upsizeThreshold`](../reference/policy.md#upsize-threshold) (defaults: 5%, with `minIncrease` 10m for CPU and 15Mi for memory). A recommendation moves by a few millicores between reconciles, and evicting a pod for each of them would recycle a steady workload without end.

What happens to such a pod:

- With in-place resize, the running pod is resized in place: it gets every increase, however small.
- Without it, or when the pod is not Running, or when the resize is rejected or the kubelet cannot enact it, the pod keeps what it runs until it is replaced by a rollout, a scale event or a node drain. The webhook gives the replacement the exact recommendation.
- Such a pod is not stale: it does not count in `k8s_sustain_workload_stale_pods` and does not make the workload [Drifted](../guides/dashboard.md#risk-state), as a suppressed decrease does not. The `WorkloadRecommendation` and its trace still show the new values, and `k8s_sustain_recycle_suppressed_total{direction="increase"}` counts the pods an increase was left unapplied on.

Where the class ends:

- A request increase at or above the threshold, on any request of any container, makes the pod's whole change a request change, applied like any other: resized in place, or evicted where it cannot be. The replacement gets the smaller increases with it. A request decrease past the downsize threshold does the same.
- A limit raised because the request rose (a limit never ends below its request, see the [Policy reference](../reference/policy.md#cpulimits-memorylimits)) belongs to that request's change: the pod is evicted for it when the request's increase reaches the threshold, and not otherwise.
- A staged resize the kubelet has not enacted is measured from what the pod runs. While the request its spec carries is above the enacted one by less than the threshold, no verdict of the kubelet evicts the pod or makes it stale. Small increases staged one after another add up: once the spec is a full threshold above what the pod runs, the pod is stale and the verdict counts (see [Resizes the kubelet has not enacted](#resizes-the-kubelet-has-not-enacted)).
- With both `percent` and `minIncrease` at `0`, a pod is evicted for every increase.

## Kinds that are never evicted

Three kinds opt out of the eviction path entirely, on the same reasoning: evicting the pod would destroy work that nothing will redo. For all three, in-place resize is the *only* post-creation correction, so on a cluster without in-place support the running pod simply keeps its original resources. A resize of a request the kubelet reports `Deferred`, `Infeasible` or `Error` is never turned into an eviction either, however long it waits: the pod stays stale and the workload Drifted until the kubelet enacts the resize or the pod ends.

### CronJobs and Jobs

The controller never mutates the CronJob or Job spec and never evicts a job pod (which would kill the run). Job pods are found via the `batch.kubernetes.io/job-name` label and confirmed by controller ownerRef back to the Job (itself ownerRef-checked against the CronJob). Running job pods are resized in place when the cluster supports it (see the [version matrix](#version-matrix)); otherwise they finish on their original resources and, for a CronJob, the next run gets the new values from the webhook. A standalone Job (`job: Ongoing`) has no next run, so in-place resize is its only correction.

### Bare pods

Bare pods opted in via `k8s.sustain.io/owner-name` (kind `Pod`) are the third member of that family, and the strongest case of it: no controller exists that could recreate an evicted bare pod, so eviction would not disrupt the workload — it would delete it. Under `pod: Ongoing` their running pods **are** resized in place, through the same `pods/resize` machinery; an in-place resize needs no controller behind it, and without it a long-running Airflow task would keep whatever it was admitted with for its entire life. Under `pod: OnCreate`, nothing is applied to a running pod at all and the recommendation reaches the identity's next pod through the webhook.

Membership is decided when the identity is built rather than by a label selector: a pod with no controller `ownerReference` and a valid `k8s.sustain.io/owner-name` is a member, and only the members the policy governs are resized. A ReplicaSet-owned pod carrying the same `owner-name` annotation is therefore never a member: it groups under its Deployment. A pod of the group opted into another policy that accepts it makes the identity [Conflicted](workload-recommendations.md#conflicted-identities), and then no pod of it is resized; one whose policy does not exist or does not select it is simply left alone — see [Group membership](../guides/standalone-pods-and-grouping.md).

A container with `resizePolicy: RestartContainer` for memory restarts on a memory resize, which for a task means losing in-flight work (see [Caveats](#caveats)). Use `pod: OnCreate` if that is not acceptable. See [Standalone Pods & Identity Grouping](../guides/standalone-pods-and-grouping.md).

## Caveats

- **Any resize can be deferred or infeasible.** CPU and memory, up or down: the kubelet reports `Deferred` while the node lacks free capacity and `Infeasible` when the request exceeds what the node can ever offer. A `Deferred` resize that raises a request by at least the upsize threshold falls back to eviction after `--resize-deferred-timeout`, and any other is left to the kubelet; `Infeasible` ones fall back to eviction at once (except for the never-evicted kinds, and a staged [change that never evicts](#changes-that-never-evict-a-pod)).
- **A single-replica workload keeps its pod when a resize falls back to eviction.** By default the eviction of a workload's last Ready pod is withheld, so an `Infeasible`, failed or long-deferred resize leaves the workload Drifted instead of taking it down. Set `eviction.lastReadyPod: Evict` on the policy to trade that downtime for the resize.
- **A resize the namespace's ResourceQuota has no room for is not submitted**, and the pod is not evicted instead. It waits, and the workload is Drifted, until the quota has room. See [Changes the quota has no room for](update-modes.md#changes-the-quota-has-no-room-for).
- **The deferred deadline can evict a pod the kubelet would still have resized.** Room may free up on the node a moment after the deadline. Raise `--resize-deferred-timeout` on clusters where a full node is the normal state and room frees up slowly.
- **Memory limit decreases** only complete once the container's usage is below the new limit; until then the resize stays in progress. The pod is never evicted for it.
- **`resizePolicy: RestartContainer`** on a container restarts it for that resource's resize. For Job, CronJob and bare pods that can discard in-flight work. When the policy sets [maintenance windows](update-modes.md#maintenance-windows), that resource is resized only while a window allows `Everything`; the container's other resource is not held back.
- **VPA conflicts.** Running Vertical Pod Autoscaler alongside k8s-sustain on the same pods produces conflicting patches. Use the `k8s.sustain.io/policy` annotation to opt workloads in selectively, and exclude those workloads from VPA targets.
- **Resize status inspection:**

  ```bash
  # pending-resize verdict lives in pod conditions
  kubectl get pod my-pod -o jsonpath='{.status.conditions[?(@.type=="PodResizePending")]}'
  # actual resources currently allocated to the containers
  kubectl get pod my-pod -o jsonpath='{.status.containerStatuses[*].resources}'
  ```

## Disabling in-place updates

There is currently no toggle to force eviction-based behaviour on a supported cluster: the mode follows the detected server version. File an issue if you need a clean toggle.
