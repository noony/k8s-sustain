# Architecture Decisions

Decisions that shape how the code is structured, recorded when they were made. A record keeps its original reasoning; a later decision that changes it supersedes it rather than rewriting it.

| ADR | Decision | Status |
|-----|----------|--------|
| [0001](0001-single-identity-is-a-batch-of-one.md) | A single identity is a batch of one | Accepted |
| [0002](0002-conflicted-identity-freezes-its-recommendation.md) | A Conflicted identity freezes its recommendation | Accepted, refined by 0003 and 0007 |
| [0003](0003-a-recommendation-is-served-only-to-its-policy.md) | A Recommendation is served only to its Policy | Accepted, refined by 0008 |
| [0004](0004-governance-is-decided-on-the-pod-template.md) | Governance is decided on the pod template | Accepted, refined by 0006 |
| [0005](0005-a-limit-never-falls-below-its-request.md) | A limit never falls below its request | Accepted, refined by 0021 |
| [0006](0006-owner-name-is-read-from-the-annotation.md) | The owner-name override is read from the annotation | Accepted |
| [0007](0007-the-overview-is-built-from-the-identity-inventory.md) | The Overview is built from the identity inventory | Accepted |
| [0008](0008-a-recommendation-is-served-until-the-time-its-controller-stamped.md) | A Recommendation is served until the time its controller stamped | Accepted |
| [0009](0009-a-change-to-limits-alone-never-evicts-a-pod.md) | A change to limits alone never evicts a pod | Accepted, refined by 0011 and 0012 |
| [0010](0010-an-oom-kill-is-counted-once.md) | An OOM kill is counted once | Accepted |
| [0011](0011-a-deferred-resize-is-given-a-deadline.md) | A deferred resize is given a deadline | Accepted, refined by 0012 |
| [0012](0012-a-small-request-increase-never-evicts-a-pod.md) | A small request increase never evicts a pod | Accepted |
| [0013](0013-an-eviction-never-takes-a-workloads-last-ready-pod.md) | An eviction never takes a workload's last Ready pod | Accepted |
| [0014](0014-a-recommendation-fits-the-largest-node.md) | A Recommendation fits the largest node, never below what its signals read | Accepted, refined by 0016, 0018 and 0021 |
| [0015](0015-a-recommendation-satisfies-its-namespaces-limitranges.md) | A Recommendation satisfies its namespace's LimitRanges | Accepted |
| [0016](0016-a-daemonsets-recommendation-has-one-variant-per-node-size.md) | A DaemonSet's Recommendation has one variant per node size | Accepted |
| [0017](0017-a-resource-without-data-keeps-its-stored-recommendation.md) | A resource without data keeps its stored Recommendation | Accepted |
| [0018](0018-the-node-fit-counts-only-the-nodes-a-pod-can-land-on.md) | The node fit counts only the nodes a pod can land on | Accepted, refined by 0019 |
| [0019](0019-the-node-fit-reads-a-pods-placement-from-its-pods.md) | The node fit reads a pod's placement from its pods | Accepted |
| [0020](0020-a-request-follows-a-sustained-rise-and-holds-it-for-a-day.md) | A request follows a sustained rise and holds it for a day | Accepted |
| [0021](0021-a-container-capped-at-its-limit-gets-a-higher-one.md) | A container capped at its limit gets a higher one, at most doubled | Accepted |
| [0023](0023-a-change-the-quota-has-no-room-for-is-withheld.md) | A change the namespace's quota has no room for is withheld | Accepted |
| [0024](0024-a-policy-says-when-its-pods-may-be-disturbed.md) | A Policy says when its pods may be disturbed | Accepted |
