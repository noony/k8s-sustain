# 16. A DaemonSet's Recommendation has one variant per node size

- **Status:** Accepted
- **Date:** 2026-11-28
- **Refines:** [0014](0014-a-recommendation-fits-the-largest-node.md)

## Context

Every identity is sized from its busiest replica: the usage signals read, per container, the highest usage over all the identity's pods at each minute. That is right for replicas any node may hold, since any of them may become the busy one.

A DaemonSet's pods are not interchangeable. Each is bound to one node for life, and what an agent uses often follows its node: it watches more pods, ships more logs and scrapes more targets on a 64-core node than on a 4-core one. Sized from its busiest pod, a DaemonSet makes every node reserve what the largest node's pod needs. On a cluster of many small nodes and a few large ones, that is the largest share of the requests nothing uses, and it is paid on every node.

The same holds for the OOM floor: a kill on the large nodes raises the memory of the pods on the small ones.

## Decision

**A DaemonSet stays one identity, whose Recommendation holds one variant per node size beside its value over all nodes.**

- **Node size** is a node's `capacity.cpu` in whole cores and its `capacity.memory` rounded to the nearest GiB, written `<cores>c-<GiB>Gi` (`8c-31Gi`). Exact values: no wider buckets, no instance-type label. Prometheus derives it for the recording rules and the controller computes it from the Node; one test holds the two to the same rounding.
- **One identity, one variant per size.** The DaemonSet is governed once, has one WorkloadRecommendation and one row on the dashboard. Its Risk state stays the identity's: At risk if any size had an OOM kill, Drifted if any pod differs from the Recommendation it should run.
- **The value over all nodes stays, as the fallback.** It is computed as before and kept where it was (`status.containers`, `status.trace`). A pod gets it whenever its node's size has no variant with values: a size never seen, a size not trusted yet, a size the DaemonSet has no data for any more, a node whose size cannot be read.
- **Each variant runs the same chain on its own evidence:** the Policy's settings unchanged, the usage of the busiest pod among that size's nodes, the OOM kills of that size's pods. A kill the controller sees live counts for the size of the node it happened on, and for the fallback.
- **A size is trusted once it has been seen for 4 hours, or for the Policy's window when that is shorter** (the longer of its CPU and memory windows), and never sooner than the 10 minutes a new workload waits. It is counted from when the DaemonSet began to have data for that size, anew when data returns after a pass that had none, and an OOM kill on that size excuses it as one excuses a new workload. A variant waits for more evidence than a workload because it has an alternative a new workload lacks, the fallback, computed on the whole window, while the per-size rules start with no history. The first-seen time is stored with the variant; until trusted, the variant has no values and its pods get the fallback.
- **A size without data, whose nodes remain, loses its variant's values.** When a pass computes the DaemonSet and no resource of a size has anything to recommend from, the variant's first-seen time is unset; if the cluster has a node of the size its values go too and its pods get the fallback, the entry staying listed. Pods running with nothing recorded for them means the per-size rules stopped, and a kept value would never be corrected. ADR 0017 keeps a single resource without data, inside a variant as anywhere; a whole variant is not kept because, unlike an identity, it has the fallback.
- **A size with no node left keeps its variant** for `--recommendation-retention` after the cluster's last node of that size went away, recomputed while its window still holds samples, then it is dropped. Without a node no data is expected, so the values are kept; data returning after a gap is trusted only after the full wait, the kept values standing meanwhile.
- **Each variant is fitted to its own size** (ADR 0014's stage and floor): to the smallest capacity among the Ready, uncordoned nodes of that size, after the requests of the other DaemonSets' pods there. The fallback stays unfitted.
- **On by default.** `spec.rightSizing.daemonSetSizing` is `PerNodeSize`; `AllNodes` computes, stores and applies the fallback alone, and removes stored variants.
- **No other kind gets variants.** A pod of any other kind may be rescheduled onto a node of another size at any time.

## Consequences

- Two more kube-state-metrics series are needed, `kube_pod_info` and `kube_node_status_capacity`. Without them the per-size rules record nothing and every DaemonSet keeps its fallback alone; the controller logs the DaemonSets it has no per-size data for.
- Every rule the usage and OOM signals read has a per-size form, with `node_size` among its labels, evaluated beside it. The peak-memory rule scans its 24h of cAdvisor samples a second time.
- A shard of DaemonSets sized per node size loads one more set of samples per node size, and is planned at that cost.
- The webhook reads Nodes, to know the size of the node a pod is created for: from an informer that keeps only each node's name and capacity, never from the apiserver during an admission. The node is the pod's `spec.nodeName`, or the one node its required affinity pins it to, as the DaemonSet controller sets it. Whenever the size is not known for certain, the pod gets the fallback: a pod on a large node given a small node's variant would be under-sized.
- The controller judges each pod against the variant of the node it runs on, read the same way, so both paths give a pod the same value. It applies what it stored, not what the pass computed: a variant kept from an earlier pass is what the webhook serves. A node it cannot read fails that DaemonSet's apply for the pass rather than moving every pod to the fallback and back.
- A variant sizes the containers its own size has evidence for. A container it does not size takes the fallback's value: for that container the size is unknown. So does a resource it holds no value for, request and limit together: a size known only by a live OOM kill has memory and no CPU.
- A variant is served under the rules of the Recommendation it belongs to (ADR 0003, ADR 0008), never without the fallback.
- A new node pool starts on the fallback, the value sized for the busiest pod anywhere, and moves to its own variant 4 hours after its first samples, sooner under a Policy whose windows are shorter. That move is usually a decrease, and goes through the downsize threshold like any other.
- Sizes 1 GiB apart learn separately: two instance types whose memory rounds to different GiB share nothing, however alike they are.
- A node's size is read from its capacity, not from what it has allocatable: two nodes of one capacity with different reservations share a variant. The fit, which reads allocatable, is what keeps the variant within the tighter one.
- A variant computed from few pods rests on less evidence than the fallback. The fallback is not a floor for it: the point is to let the small nodes ask for less.

## Rejected

- **One identity per size.** It would multiply WorkloadRecommendations, dashboard rows, governance decisions and every health series by the number of sizes, and make a DaemonSet's Risk state several. The size is a dimension of one Recommendation, not of the identity.
- **Instance type, or CPU alone, as the size.** An instance-type label is provider-specific and absent on bare metal; CPU alone merges nodes whose memory, the resource an agent's working set follows most, differs several times over.
- **Trusting a size as soon as a workload, after 10 minutes.** The per-size rules start with no history, so a variant's first act would be to lower a DaemonSet's requests on 10 minutes of samples, when the fallback, with the whole window behind it, was there to wait on. A new workload has no such alternative, which is why it is trusted that early.
- **Borrowing the nearest size as the fallback.** It needs an order between sizes that two dimensions do not give, and a guess about a size with no evidence. The value over all nodes is known safe for every node: it is what every pod ran before.
