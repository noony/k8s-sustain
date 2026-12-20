# Node Optimization (Out of Scope)

k8s-sustain optimizes the **pod layer**: it right-sizes per-container CPU and
memory requests and limits so each pod asks for what it actually uses. It does
**not** optimize the **node layer** — the number, size, and type of the
machines those pods run on. That is a separate problem, and the cloud providers
already solve it well. Use a dedicated node autoscaler alongside k8s-sustain.

## Two layers, two tools

| Layer | Question it answers | Owner |
|-------|--------------------|-------|
| **Pod requests** | How much CPU/memory should this container reserve? | **k8s-sustain** |
| **Node pool** | How many nodes, of which size/type, should back these pods? | Node autoscaler (Karpenter, Cluster Autoscaler, GKE compute classes) |

The two are complementary and reinforce each other. Right-sizing requests is
what makes node autoscaling effective: the scheduler bin-packs pods by their
*requests*, so tightening requests lets the autoscaler pack more pods per node
and scale the fleet down. Inflated requests waste capacity no node autoscaler
can reclaim — the nodes look "full" even while the CPUs sit idle.

!!! tip "Order of operations"
    Roll out k8s-sustain first so requests reflect real usage, then let the node
    autoscaler consolidate the freed capacity. Right-sizing without node
    autoscaling reclaims headroom *inside* nodes but never removes a node;
    node autoscaling without right-sizing scales a fleet sized for fiction.

## Why k8s-sustain stays out of the node layer

Node provisioning is deeply provider-specific — instance families, spot/
preemptible lifecycles, zonal capacity, reservations, and pricing all differ per
cloud and change constantly. The providers ship first-party controllers that
already do this far better than a generic operator could, and reimplementing
them would add a large, cloud-coupled surface that duplicates mature tooling.
k8s-sustain deliberately stops at the pod boundary and hands the node layer to
the tools below.

## What k8s-sustain reads of the nodes

k8s-sustain reads Nodes for two things. The first is what each node has left
for a pod, so that a recommendation never asks for more than the largest node
its pod can land on holds (see [Node fit](recommendation-pipeline.md#node-fit)).
The nodes a pod can land on are those the node selector, required node
affinity and tolerations of the workload's pods admit, among the nodes that
have been `Ready` for 10 minutes and are not cordoned: a workload pinned to a
pool of small nodes is fitted to that pool, not to the largest node of the
cluster. These are read from the pods themselves, so a constraint added to
them at admission counts, and from the pod template only while the workload
has no pod. A node also counts only when it has left what the pod requests of
every other resource (GPUs, huge pages, ephemeral storage) and when the pod's
volumes can be used from it: a pod bound to a disk of one zone is fitted to
the nodes of that zone. A
node offers its `allocatable` less the requests of its DaemonSet pods and
static pods, less a margin of 1%. Nodes an autoscaler could add are not
counted, and a pool scaled to zero leaves its pods unfitted rather than fitted
to nothing. So does a pod that already uses more than any of its nodes holds:
a pod is only ever fitted to a node that holds what it uses. The second is each node's size, its CPU cores and its memory to the nearest
GiB: a DaemonSet's pod stays on one node for life, so a DaemonSet gets one
recommendation per node size, computed from its pods on nodes of that size and
fitted to them, and each of its pods runs the one of its own node's size (see
[DaemonSets and node sizes](recommendation-pipeline.md#variants)). A small
node no longer reserves what the largest node's pod needs.

It needs only `get`/`list`/`watch` on `nodes` for that, in the controller and
in the webhook, which sizes the node a DaemonSet's pod is created for, and the
same on `persistentvolumeclaims`, `persistentvolumes` and `storageclasses`, in
the controller and the dashboard, to tell which nodes a pod's volumes can be
used from. It still does not
manage nodes: it never creates, resizes, cordons, drains or deletes one, and it
does not choose instance types or node pools. A node's size is read, never
chosen. A cluster whose large nodes are provisioned on demand is not sized down
to the small nodes present at a given moment either: the fit never lowers a
request below the usage it observed, and a node size that has scaled to zero
keeps its recommendation for the retention window.

## Recommended node autoscalers

=== "AWS (EKS)"

    Use [**Karpenter**](https://karpenter.sh/). It provisions right-sized nodes
    just-in-time from pending pods, consolidates underutilized nodes, and
    handles spot interruptions. Pairs naturally with k8s-sustain: tighter pod
    requests give Karpenter a more accurate target to bin-pack and consolidate
    against.

=== "GKE"

    **First-party (recommended):** use
    [**compute classes**](https://cloud.google.com/kubernetes-engine/docs/concepts/about-custom-compute-classes)
    with Node Auto-Provisioning, or **GKE Autopilot** where Google manages nodes
    entirely. Compute classes let you declare fallback priorities (e.g. Spot →
    on-demand) and machine families per workload while GKE handles provisioning
    and consolidation. GKE's node autoscaling is built on the Cluster Autoscaler
    backed by Managed Instance Groups — there is no official Google or
    `kubernetes-sigs` Karpenter provider for GKE.

    **Karpenter on GKE (preview):** if you specifically want Karpenter's model
    on GCP, a community provider exists —
    [`cloudpilot-ai/karpenter-provider-gcp`](https://github.com/cloudpilot-ai/karpenter-provider-gcp).
    It is in **preview and not recommended for production**; for production GKE
    clusters, prefer the first-party compute classes / Autopilot path above.

=== "Azure / other"

    [**Karpenter for Azure** (AKS Node Auto-Provisioning)](https://learn.microsoft.com/en-us/azure/aks/node-autoprovision)
    brings the same model to AKS. On any cluster, the
    [**Cluster Autoscaler**](https://github.com/kubernetes/autoscaler/tree/master/cluster-autoscaler)
    is the portable, provider-agnostic baseline when a Karpenter-style
    provisioner isn't available.

## What about VPA?

The Kubernetes [Vertical Pod Autoscaler](https://github.com/kubernetes/autoscaler/tree/master/vertical-pod-autoscaler)
occupies the *same* layer as k8s-sustain (pod requests), not the node layer —
it is an alternative, not a complement. See
[Architecture](architecture.md) and the
[Recommendation Pipeline](recommendation-pipeline.md) for how k8s-sustain
approaches that layer. For horizontal (replica) scaling alongside vertical
right-sizing, see [Autoscaler Coordination](autoscaler-coordination.md).
