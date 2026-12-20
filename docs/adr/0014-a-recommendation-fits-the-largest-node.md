# 14. A Recommendation fits the largest node, never below what its signals read

- **Status:** Accepted
- **Date:** 2026-11-28
- **Refined by:** [ADR 0016](0016-a-daemonsets-recommendation-has-one-variant-per-node-size.md) — a DaemonSet's variants are fitted, each to the nodes of its own size; only its all-nodes Recommendation stays unfitted.
- **Refined by:** [ADR 0018](0018-the-node-fit-counts-only-the-nodes-a-pod-can-land-on.md) — the capacity is that of one node the pod can land on, after its node selector, required node affinity and tolerations, not the cluster's highest CPU and highest memory taken apart.

## Context

Nothing in the chain looked at a node, or at a pod as a whole. Each container's request went through its signals, headroom, the min/max clamp and autoscaler coordination on its own, and the result could exceed what any node of the cluster can hold: headroom on a container already using most of a node, the coordination factors (an overhead of up to `110 / target`, a replica factor of up to 2), or simply the sum of a pod's containers. The webhook then injected that request into every new pod of the identity, and each one stayed Pending; an in-place resize toward it was reported `Infeasible` and fell back to an eviction whose replacement could not be scheduled either.

The obvious bound, the largest node present, is wrong on its own. On a cluster whose large nodes exist only on demand (node auto-provisioning, a pool scaled to zero), the nodes present when a pass runs are the small ones. Capping every request to them would size a workload down below what it uses, on the evidence of nodes that merely happen to be absent.

Which nodes a given pod may land on is a scheduler question: node selectors, taints and tolerations, affinity, topology spread, and the limits of each node pool. Answering it would mean reimplementing scheduler predicates, per provider.

## Decision

**A Recommendation's requests are fitted to what the largest node can hold, judged on the pod, and never lowered below what its signals read.**

- **The capacity** is, per resource, the most a pod can request on any node now: over the nodes that are Ready and not cordoned, the highest allocatable less the requests of the DaemonSet-owned pods running on that node. CPU and memory are taken independently: it is an upper bound, not a node.
- **The stage is the last of the request side and judges the pod.** The pod request of a resource is the sum of the final requests of the identity's regular and sidecar containers; a container the Policy does not recommend counts with the request it declares. When that sum exceeds the capacity, every recommended container's request is lowered by one common factor so the sum fits. A classic init container, which runs before the others, is fitted on its own. The limit side runs after it, so each limit derives from the fitted request.
- **Never below the evidence.** The stage does not lower a request below what its signals contributed, base signals and adjusters, before headroom, nor below `minAllowed`. It trims only headroom and coordination. Observed usage is itself proof that a node held the container, so a cluster whose large nodes are absent at the pass is not sized down to its small ones. A container its floor holds leaves the others to give up more, and when the floors alone exceed the capacity the requests stay at their floors.
- **The Policy chooses**: `spec.rightSizing.nodeFit` is `Largest` by default and `Disabled` leaves requests as computed. It is a Policy setting so that a Simulation can show the effect of disabling it.
- **DaemonSet identities are never fitted.** A DaemonSet's pods must fit every node the DaemonSet targets, after its node selection, not the largest node of the cluster.
- A request the stage lowered was set by no signal, as after a clamp. The stage is traced only when it lowered a request, with the capacity, the pod request it judged and, when it held, the floor.
- Capacity has no history: a Simulation's history is fitted to today's, as it is coordinated with today's autoscaler. A capacity that cannot be read leaves the pass unfitted rather than failed.

## Consequences

- Node selectors, taints, tolerations and affinity are not modelled. A pod confined to a pool smaller than the cluster's largest node can still get a request no node it may use can hold, and stay unschedulable. The fit prevents the requests no node at all could hold; a pod that stays Pending for another reason is for the apply step to contain, after the fact.
- Because CPU and memory are bounded independently, a pod can fit each bound and still fit no single node.
- On a cluster whose largest node is absent at the pass, headroom and coordination are trimmed toward the nodes present, down to the usage the signals read and no further. The request recovers at the first pass that sees the larger node.
- A request can remain above every node: when the usage itself, the OOM floor or `minAllowed` exceeds the capacity, the floor wins. The trace says so (`floor`).
- DaemonSets are not fitted at all, so a DaemonSet request can still exceed its smallest target node.
- The controller and the dashboard read Nodes (`get`, `list`, `watch`), and the Pods they already read. Nothing is ever written to a Node.
- `recommender.Compute` no longer sizes one container at a time: it runs the request side of every container, the pod-level stage, then the limit side of every container. A stage that must see several containers at once has a place to go.
