# 19. The node fit reads a pod's placement from its pods

- **Status:** Accepted
- **Date:** 2026-12-20
- **Refines:** [0018](0018-the-node-fit-counts-only-the-nodes-a-pod-can-land-on.md)

## Context

The node fit of 0018 reads what a pod asks of a node, its placement, from the pod template of each member. Three things make the template the wrong place to read it.

- **Admission adds constraints the template does not show.** The `PodNodeSelector` admission plugin gives a pod its namespace's node selector, and a mutating webhook can add a node pool, a zone or a toleration. The pod is bound by them and the template is not, so the fit counted nodes the pod cannot land on.
- **A Rollout can have no template.** An Argo Rollout that names its template through `workloadRef` carries none of its own, and was fitted as if it asked nothing of a node.
- **The pods of one workload can differ.** During a rollout that changes the placement, the old pods and the new ones ask for different nodes, and a template describes only the new ones.

0018 also counted a node as a candidate on node selector, required node affinity and taints alone, and listed what it left out. Two of those omissions tie a pod to a kind of node as firmly as a selector does: a pod bound to a zonal disk, and a pod asking for a GPU, were fitted to nodes they cannot land on.

## Decision

**A member's placement is read from its pods when it has any, and from its pod template otherwise.**

1. **Pods first, never both.** A pod's spec is the template as admission left it, so it already holds everything the template asks. A node is never asked to satisfy the template and the pods at once.
2. **Every pod of the member counts**, whatever its phase (Pending, Running, Succeeded, Failed), unless it is terminating. Each distinct placement among them counts as one more member of the identity does under 0018: it has its own candidates and its own node, and the pod is fitted to the tightest of their bounds, per resource. A placement with no candidate, or with none that holds the pod's floors, bounds nothing. Placements that ask the same of a node are one.
3. **Where a pod runs is never read.** `spec.nodeName` and the node a pod is on say where it landed, not what it asks for: a pod that happens to run on a small node is not bound to small nodes.
4. **A Rollout with a `workloadRef` and no pod** takes the placement of the template it refers to, a Deployment's or a ReplicaSet's.
5. **The inventory maps pods to members**, through the controller owner chain and by UID, as the apply step proves ownership: a pod whose labels a selector matches is not thereby the workload's. Nothing else reads a pod for its placement.
6. **Unchanged:** a DaemonSet, whose variants are fitted to the nodes of their size (0016); a bare pod, which is its own spec already; an identity without a member, which asks nothing of a node; a Simulation, which reads the same inventory and takes no placement of its own.

### What a placement holds

Beside the node selector, the required node affinity and the tolerations of 0018, a placement holds the pod's other resources and its volumes, read where the placement is read: from the pods, or from the template.

1. **A candidate holds every resource the pod requests besides CPU and memory**: an extended resource such as a GPU, huge pages, ephemeral storage. The pod's request, summed as the scheduler sums it, is at most the node's allocatable less what its DaemonSet pods and mirror pods request of it. There is no margin: these are counted in whole units, and 1% off one GPU would exclude every node. The Policy still sizes CPU and memory only.
2. **A candidate satisfies the node affinity of every PersistentVolume the pod's claims are bound to** (`spec.nodeAffinity.required`), matched by the helper Kubernetes publishes for it. A volume pinned to one node leaves that node as the only candidate.
3. **A claim not yet bound** constrains the pod by its StorageClass's `allowedTopologies` when the class has some, and not at all otherwise.
4. **Volumes are per pod.** Each replica of a StatefulSet has its own, possibly in different zones, and each pod's volumes belong to its placement, so the workload is fitted to the tightest of its replicas' bounds.
5. **With no pod, only the claims the template names are read.** A StatefulSet without a pod has no volume constraint: the claims it would create are never guessed from their naming pattern.
6. **A read that fails or finds nothing drops that one constraint**: a claim, a volume or a class that is gone, or a list that fails, asks nothing of a node, as a rule that is not modelled asks nothing. It never leaves a pod without candidates.
7. **Still not modelled:** the zone labels of a PersistentVolume without node affinity, the number of volumes a node attaches, pod affinity and anti-affinity, topology spread, host ports and a runtime class's overhead. Every omission adds candidates: the bound is looser than the truth, never tighter.

The controller's and the dashboard's ClusterRoles gain `get`, `list` and `watch` on `persistentvolumeclaims`, `persistentvolumes` and `storageclasses`; the controller's informers keep of them only what is read. The webhook reads none.

The `nodeFit` stage of a trace gains one fact, `placement`: `pods` or `template`, for the placement the capacity comes from. There is no Policy field: `nodeFit: Disabled` remains the only switch.

## Consequences

- A constraint added at admission bounds the Recommendation as soon as one pod carries it.
- A rollout to another node pool is fitted to both pools until its last old pod is gone: a move to larger nodes raises the Recommendation only once the rollout ends, and the new pods are admitted with the earlier, smaller one until then.
- A pod left behind on an old, smaller pool bounds its workload for as long as it lives, a Failed or Succeeded pod included until it is deleted.
- A workload without pods, scaled to zero or between two runs of a CronJob whose pods were cleaned up, is fitted to its template, so its fit can change when its first pod appears.
- A snapshot of the inventory lists the pods in scope whatever kinds it holds, and the ReplicaSets and Jobs that stand between a pod and its workload. All three were read already by the apply step; the dashboard, whose reads are not cached, makes one more List per snapshot.
- Three more cluster-wide reads, in the controller and the dashboard, and the permissions for them. The controller holds one informer for each, reduced to a few fields per object.
- A workload with replicas in several zones is fitted to the zone with the smallest nodes.
- A workload's fit can tighten when its claims bind: an unbound claim asks at most for its class's topologies, a bound one for its volume's.
- Nothing in the trace says which constraint excluded which node.

## Rejected

- **Requiring a node to satisfy both the template and the pods.** A pod already carries its template's constraints, so the conjunction adds nothing while the two agree, and during a rollout that changes the placement no node satisfies both: the workload would be left unfitted exactly when its placement is in doubt.
- **The newest pod alone.** One read is cheaper and follows a rollout at once, but the old pods are still to be resized or replaced with the same Recommendation, on the nodes they ask for.
- **Running the scheduler's filter plugins** on a pod of the member. Rejected in 0018 for what it imports and tracks; reading the pod's own spec gives the constraints admission added without it.
- **Matching a volume's zone labels** when it has no node affinity. The scheduler still honours them, but they are the convention of older provisioners: a volume a CSI driver provisions carries a node affinity, which a published helper matches, where the labels would be matched by code of ours. It stays an omission, and like the others it only adds candidates.
- **Guessing a StatefulSet's claims** from `<template>-<name>-<ordinal>` while it has no pod. The claims may not exist, may be left over from another StatefulSet of the same name, and the ordinals a StatefulSet will use are not known from its spec alone.
