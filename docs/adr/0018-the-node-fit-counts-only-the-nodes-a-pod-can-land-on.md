# 18. The node fit counts only the nodes a pod can land on

- **Status:** Accepted
- **Date:** 2026-11-30
- **Refines:** [0014](0014-a-recommendation-fits-the-largest-node.md)

## Context

The node fit of 0014 bounded a pod by the cluster: per resource, the most any Ready, uncordoned node had left once its DaemonSet pods were served. Four things made that bound wrong for the pod it was applied to.

- **A pinned pod was fitted to a node it cannot use.** A workload with a `nodeSelector`, a required node affinity, or no toleration for a tainted pool was fitted to the largest node of the cluster. Pinned to a pool of small nodes, it was still recommended more than its nodes hold, and its new pods stayed Pending.
- **The bound was made of two nodes.** CPU and memory were maximised independently, so a cluster with a CPU-rich node and a memory-rich node gave a bound no node offers. A pod could fit it and fit no node.
- **Mirror pods were not counted.** A static pod holds its requests on its node for the node's life, as a DaemonSet pod does. Its mirror pod is owned by the Node, not by a DaemonSet, so it was not subtracted, and a control-plane node looked emptier than it is.
- **A node counted from the first read that saw it Ready.** A large node that lived a few minutes raised Recommendations, which dropped again when it left: two changes to every pod it touched, for a capacity that was never there to stay.

## Decision

**A pod is fitted to one node it can land on: among the nodes its pod template is admitted on that hold what it uses, the one on which it keeps the most.**

### Which nodes count

1. **Candidates are per pod template.** A node is a candidate for a member when it is Ready, not cordoned, and
   - its labels and name satisfy the template's `nodeSelector` and its `requiredDuringSchedulingIgnoredDuringExecution` node affinity, `matchExpressions` and `matchFields`, terms ORed, as the scheduler matches them;
   - every `NoSchedule` and `NoExecute` taint it carries is tolerated by the template's tolerations. `PreferNoSchedule` only ranks nodes and is ignored.

   The matching is done by the helpers Kubernetes publishes for it (`k8s.io/component-helpers`), not by code of ours.
2. **A bare pod** is matched with its own spec.
3. **An identity with several members must fit each of them.** Each member has its own candidates and its own node, and the pod is fitted to the tightest of the members' bounds, per resource. A member without a candidate, or with none that holds the pod's floors, bounds nothing. An identity without a member, Departed, asks nothing of a node: every node Ready long enough is a candidate.
4. **No candidate means no capacity known.** Nothing is fitted, as when the cluster has no schedulable node. A pool scaled to zero is not a capacity of zero.
5. **Only a candidate that holds the pod's floors counts.** The floors are those of 0014: what each container's signals read, before headroom, and `minAllowed`, both resources at once, with the containers the Policy does not size at the request they run with. The fit lowers no request below its floor, so a pod trimmed to a node that does not hold its floors fits neither that node nor any other; when no candidate holds them the pod is left as computed. This replaces 0014's requests held at their floors above the capacity, which now happens only to a DaemonSet's variant.
6. **A container the Policy does not size counts for the request the apiserver gives it:** the one it declares, else the limit it declares.

### What a node offers

1. **One node bounds both resources.** A candidate offers a pair: its free CPU and its free memory. The pod is fitted to the candidate, among those that hold its floors, with the highest `min(1, free CPU / wanted CPU, free memory / wanted memory)`, where wanted is what the pod asks before the fit; ties go to the same ratio taken with the CPU the pod asks once its integer CPU is rounded up (below), then to the higher sum of the two ratios, then to the larger CPU. A node that holds the pod as it is therefore always wins, and nothing is trimmed. The stage is handed the candidates' distinct pairs, without those another pair equals or exceeds on both resources, never node objects.
2. **Mirror pods are subtracted** with the DaemonSet pods.
3. **A margin of 1%** of what is left is kept back, per resource. It is a constant.

### The node and integer CPU

1. **The node is picked knowing what the rounding to integer CPU would ask of it.** Under a Policy that keeps integer CPU, each qualifying container whose own bounds (`maxAllowed`, a LimitRange's `max`) admit the next integer CPU counts for it in a second ratio, which breaks the ties of the first. When a candidate holds the pod with every such container rounded up, the pod is fitted to one that does and each is rounded up; otherwise, of the candidates that hold the pod as it is, the one with the most CPU wins. The order of the stages is unchanged, node fit, LimitRange, integer CPU, and the rounding stays within the node the fit picked, so the pod as recommended fits that node and the `nodeFit` and `integerCPU` stages of a trace speak of the same node.
2. **Keeping what the pod wants comes before the integer.** The second ratio only breaks ties: a node on which the pod would give up more CPU or memory is never picked for the rounding.
3. **The rounding never goes below the floor.** A request that cannot be rounded up is rounded down only to an integer CPU at or above the container's floor, and otherwise stays as it was, unrounded, with the bound that stopped it recorded (`bounded`). A pod that is not fitted is rounded without regard to any node.

### When a node starts counting

1. **A node counts once it has been Ready for 10 minutes**, read from its `Ready` condition's `lastTransitionTime` against the clock of the caller. Nothing is remembered: the controller and the dashboard decide alike, and a restart changes nothing. A node that stops being Ready, or is cordoned, stops counting at once. It is a constant.
2. **When every candidate is younger than that**, no capacity is known and nothing is fitted.

A DaemonSet's variants (0016) keep their own rule, the tightest node of their size once the other DaemonSets' pods there are served, and gain the mirror pods and the margin. Candidates, the choice of one node and the 10 minutes do not apply to them: a DaemonSet's pod is already on its node.

`nodeFit: Largest | Disabled` keeps its values and its default; `Largest` now reads "the largest node the pod can land on". The stage's trace gains `candidates`, the number of candidate nodes.

## Consequences

- Capacity is per pod template, not one value per cluster. A pass asks once per distinct set of constraints among its identities' members, against one read of the Nodes and Pods shared for a minute.
- A pod pinned to a pool is fitted to that pool. A pod that tolerates nothing is no longer fitted to a tainted node it cannot reach, so a cluster whose largest nodes are tainted fits untolerating pods to the others.
- The scheduling rules that are not modelled still let a fitted pod stay unschedulable: pod affinity and anti-affinity, topology spread, the node affinity of a volume, host ports, extended resources and a runtime class's overhead. The apply step contains a pod that stays Pending, after the fact.
- A new node takes 10 minutes to raise a Recommendation, and a node that flaps to NotReady starts its 10 minutes again.
- Nodes an autoscaler could add are still not counted. The floor of 0014 remains what keeps a workload from being sized below its usage on the evidence of absent nodes, and a pool at zero leaves its pods unfitted rather than fitted to nothing.
- A pod that uses more than any of its candidates holds keeps its headroom: it is unschedulable with or without it, and the first pass that sees a node holding its usage fits it again.
- Under a Policy that keeps integer CPU, a container can end with a fractional request, at its usage, where no node or bound admits the integer above it. It then runs in the shared pool; an integer below its usage would have kept the exclusive cores and starved it.
- The bound is a node the pod can run on, so a fitted pod fits a real node. In exchange a pod no candidate holds whole is trimmed on one resource to keep more of the other, where two independent bounds would have trimmed neither as much.
- The margin lowers every bound by 1%, including a DaemonSet variant's.
- The inventory carries, per member, what its pod template asks of a node. No new read and no new permission: Nodes and Pods were read already.

## Rejected

- **Running the scheduler's filter plugins.** It would answer the unmodelled rules too, but it means importing `k8s.io/kubernetes`, which is not published to be imported, building the scheduler's snapshot of every pod and volume, and tracking each release's plugin set. The constraints that tie a pod to a kind of node are the three modelled here; the others mostly say which node among equals.
- **Remembering past capacity**, in process state or in Prometheus, to count a node pool that is at zero now or to smooth nodes that come and go. State in the process makes the controller and the dashboard disagree and changes the answer at a restart. A capacity series would add a rule and a signal for what the floor already covers: usage that a node once held is not trimmed.
