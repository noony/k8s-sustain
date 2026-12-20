# 12. A small request increase never evicts a pod

- **Status:** Accepted
- **Date:** 2026-11-28

## Context

The apply step withheld small decreases, through the downsize threshold, and applied every increase, however small: under-provisioning was the risk it never traded. On the in-place path that costs nothing, since a resize restarts no container. On the eviction path it means a pod is evicted for one millicore: on a cluster below 1.33, for a pod that is not Running, and wherever an in-place resize falls back to eviction.

A Recommendation is a percentile over a window of days. On any sizeable workload it moves by a few millicores or mebibytes between passes, up as often as down. So on a cluster without in-place resize, a workload whose usage is steady lost a pod at most passes, one at a time, for an increase no scheduler and no container would notice. The same pods counted stale until their turn came, so the identity read Drifted most of the time.

ADR 0009 already names a class of change that is worth applying and not worth a restart: a change to limits alone is resized in place where it can be, waits for the pod's replacement where it cannot, and is not drift. A request increase too small to matter belongs to the same class.

## Decision

**A request increase below the Policy's upsize threshold never evicts a pod, and a pod waiting for one is not Drifted.**

- A request increase below the upsize threshold is treated as a change to limits alone is (ADR 0009): resized in place where the cluster supports it, otherwise left to the pod's replacement, which the webhook gives the exact Recommendation; never evicted, and not stale. An increase at or above the threshold on any request of any container makes the whole pod a request change, applied as before, small increases of its other requests included. Decreases keep their own rule, the downsize threshold.
- The threshold is per resource: `max(percent% of the current request, minIncrease)`, set with `resourcesConfigs.<cpu|memory>.upsizeThreshold`, mirroring `downsizeThreshold`. It defaults to 5%, with at least 10m of CPU or 15Mi of memory. Setting both to 0 evicts for every increase.
- In-place resizes stay ungated. On a cluster with in-place resize a running pod still gets every increase, as it gets every change to limits alone. The threshold decides only whether a pod may be evicted for an increase and whether it counts stale.
- The kubelet's verdict on a staged resize (ADR 0011) follows the same rule. A staged resize that raises a request by less than the threshold, measured from the request the kubelet enacted to the one the spec carries, is no more a reason to evict the pod, or to count it stale, than the same increase was before it was submitted: `Infeasible`, `Error` or `Deferred` past the deadline, the pod keeps what it runs. The raise is measured from what the pod runs, so small increases staged one after another add up, and the pod is stale, and evicted on a verdict, once together they reach the threshold. A container whose enacted resources the kubelet does not report still counts as a request change.
- The one predicate of `internal/workload` still decides what a pass applies, the stale count and the eviction gate. A change to limits alone and a small request increase are one class there, the changes that never evict: a pod with only such changes pending counts as running the Recommendation everywhere, as evidence for the eviction gate too.
- `k8s_sustain_recycle_suppressed_total` gains a `direction` label. An increase is counted when a pass leaves it unapplied on a pod it neither resized nor evicted, once per resource per pod per pass.

## Consequences

- A pod can run slightly under its recommended request until it is replaced by a rollout, a scale event or a node drain: by less than 5%, or less than 10m of CPU or 15Mi of memory, with the defaults. Such a pod is not stale and its identity is not Drifted, so nothing but the suppressed counter reports the wait.
- On a cluster without in-place resize a steady workload is no longer evicted pass after pass. A pod is evicted once the Recommendation has moved away from what it runs by the threshold, in either direction.
- The stored Recommendation is exact, and so is what the webhook injects: pods of one workload can run requests that differ by less than the threshold, the older ones a little lower.
- The threshold applies to every request increase, one the OOM floor asks for included. The floor is 20% above the limit the container was killed at, far above the default threshold; a Policy that raises the threshold past that leaves the pods of a killed container's workload on their old request until they are replaced, where they cannot be resized.
- On a cluster with in-place resize nothing changes for a pod the kubelet resizes. Only the fallbacks are gone for a small increase: the eviction of a pod that is not Running, of one whose resize is rejected, and of one whose staged resize the kubelet cannot enact.
