# 13. An eviction never takes a workload's last Ready pod

- **Status:** Accepted
- **Date:** 2026-11-28

## Context

A pod that cannot be resized in place is evicted, so that the webhook gives its replacement the Recommendation. Every eviction goes through one gate: the `safe-to-evict` annotation, the health of the replacements already running the Recommendation, then the Eviction API, so PodDisruptionBudgets apply. Nothing in it looked at how many of the workload's pods were Ready.

A single-replica Deployment without a PodDisruptionBudget therefore went down each time its pod was evicted, until the replacement was Ready: on a cluster below 1.33 for every request change past the thresholds, and on a newer one whenever the in-place resize falls back to eviction (a pod not Running, a resize rejected as `Invalid` such as a QoS class change, an `Infeasible` or `Error` verdict, a `Deferred` increase past its deadline, ADR 0011). The same held for a larger workload whose other pods were not Ready. A resource change is an optimisation; losing availability for it is a poor trade to make on the operator's behalf, and one a PodDisruptionBudget only prevents for those who wrote one.

## Decision

**By default, an eviction that would leave a member with no Ready pod is withheld.**

- The eviction is withheld when the pod is Ready and no other live pod of the member is. The rule is about the last Ready pod at any size, not about one replica: it holds the one Ready pod of a member of ten as it holds the pod of a member of one. A pod that is not Ready is always evictable under it, since it serves nothing; a terminating pod does not count as Ready.
- The pod that is kept stays stale, so its identity is Drifted. It is corrected by an in-place resize, or by its next replacement for another reason, a rollout or a node drain.
- The Policy chooses: `spec.rightSizing.update.eviction.lastReadyPod` is `Keep`, the default, or `Evict`, which is the behaviour before this decision.
- PodDisruptionBudgets are not read. The rule does not look for one that would allow the disruption: `Evict` is how an operator says the downtime is acceptable.
- It is judged at each eviction, on a fresh list of the member's own pods, by the ownership check every apply uses, and not on the list the pass started from: after an eviction and the wait for its replacement, the Ready pods are no longer the ones the pass listed. A pod kept early in a pass is asked again once the pass has replaced others, as the last wait for a replacement left it: one that is gone, or that the pass would no longer evict, is not asked again.
- It is one check in the one place an eviction is created, so it holds whatever led there. Only the kinds that evict are concerned. For a DaemonSet it is the member's last Ready pod across all nodes, so it rarely binds; the gap on a node while its pod is replaced is inherent to the kind.
- A withheld eviction is not a failure: the member is not failed and its identity not Blocked. The result of the apply names the pods whose eviction was withheld, and the pass logs them at info. No event is emitted: it would repeat every pass.

## Consequences

- On a cluster without in-place resize, a single-replica workload under `Keep` is right-sized only when its pod is replaced for another reason. It shows as Drifted meanwhile, for as long as that takes.
- On a cluster with in-place resize nothing changes for a pod the kubelet resizes. A single-replica workload whose resize falls back to eviction stays on its old resources and Drifted, where it used to be taken down and replaced.
- The rule holds for every request change, one the OOM floor asks for included. On a cluster without in-place resize, a single-replica workload whose container is OOM-killed and restarts in place gets its raised memory only if a pass finds the pod not Ready, or when the pod is replaced for another reason.
- The default changes: a Policy that relied on evictions to right-size single-replica workloads now has to say `lastReadyPod: Evict`.
- A workload protected by a PodDisruptionBudget that would have allowed the eviction is held all the same under `Keep`.
- Each eviction under `Keep` costs one more list of the member's pods.
- Drifted now covers a state the controller will not leave on its own. The log line is the only place that says why.

## Rejected

- **A clone outside the ReplicaSet**: creating a pod next to the workload's own with the Recommendation, then having the ReplicaSet adopt it by moving its `pod-template-hash` label, and removing the old pod once the clone is Ready. It gives zero downtime, but it is invasive: it creates pods the workload controller did not, depends on how that controller adopts and counts pods, and bypasses it for the one thing it exists to do.

## Deferred, viable

- **A rollout restart through the pod template's `kubectl.kubernetes.io/restartedAt` annotation.** The workload controller then surges a replacement and removes the old pod once it is Ready, with zero downtime, and the webhook sizes the replacement. It is left out for scope: it is a second way of replacing pods, with its own failure modes, and it gives up the rule that the controller never writes a workload's spec. GitOps drift is not the obstacle. Argo CD's three-way diff ignores a field that is only in the live object, and its own Restart action writes this annotation. Flux reverts it only for field managers prefixed `kubectl`, so a field written under the controller's own manager is left alone. Both are read from the documentation and the source, not tested.
