# k8s-sustain

Right-sizes the CPU and memory of Kubernetes workloads from their observed usage, governed by cluster-wide Policies that workloads opt into.

## Language

### Workloads

**Identity**:
The unit a recommendation is computed for: one namespace, owner kind and owner name, possibly spanning several member objects. Every count of "workloads" is a count of identities.
_Avoid_: target, entry, workload (when the unit is meant)

**Member**:
One live object (a Deployment, Job, bare Pod, …) that belongs to an identity. A member is governed by the Policy it opts into when that Policy exists, manages its kind and selects it: accepts its namespace, and its pod template's labels (a bare Pod's own), never the object's own labels. An identity's containers are the union of its governed members' containers, the newest member's winning for a container several declare, and its age runs from its earliest governed member or from when it was first seen, whichever is older. A finished standalone Job and a CronJob's Jobs are never members.
_Avoid_: representative

**In-place-only kind**:
A kind whose pods are never evicted, only resized in place where the cluster supports it: CronJob, Job and bare Pod. Evicting one of their pods would destroy work nothing redoes. Every other kind's stale pods are evicted when they cannot be resized.
_Avoid_: job-like, never-recycled

**Departed**:
An identity with no live members, whose WorkloadRecommendation is kept for the retention window and still recomputed by the Policy it names. A standalone Job that has finished is departed.
_Avoid_: inactive, gone

**Conflicted**:
An identity whose members are governed by different Policies. No Policy governs it until they agree: its Recommendation is frozen as the last governing Policy left it, nothing is recomputed or applied, and only pods opting into that Policy still receive it, for the retention window. A member that opts out, or whose Policy does not accept it, is no party to a conflict.

**Too young**:
An identity younger than its Policy's minimum age, which gets no Recommendation yet.

**Node size**:
A node's CPU cores and its memory rounded to the GiB. Nodes of one size are treated alike.
_Avoid_: instance type, node pool, node group

### Recommendations

**Policy**:
A cluster-wide rule set that governs the identities whose members it accepts: which kinds it manages, how it computes recommendations, and how it applies them. An identity is governed by at most one Policy, and an identity in an excluded namespace by none, whatever its members opt into; the controller, the webhook and the dashboard exclude the same namespaces.

**WorkloadRecommendation**:
The stored record of one identity's Recommendation, the Policy that computed it, until when the webhook may serve it, and the outcome of the controller's last decision for it (Computed, NoData, Too young, FetchFailed, Conflicted). The governing Policy writes it; the webhook only asks for one, and records the containers of identities no reconcile sees alive.
_Avoid_: cache entry, wlrec (outside kubectl)

**Recommendation**:
The requests and limits an identity's pods should run, as held in its WorkloadRecommendation. A DaemonSet's holds one variant per node size beside its all-nodes value. It fits the largest node its pods can land on, one node for both CPU and memory, never below what its signals read, where what they ask of a node (its labels and taints, their other resources, their volumes) is read from the pods themselves, and from the pod template only while there is no pod; when no such node holds what the pod uses, it is left unfitted. It satisfies the LimitRanges of its namespace, which win over the Policy's own bounds. A resource a pass has no data for keeps the value it had. It is served only to pods of the Policy that computed it: an identity another Policy adopts gets none until that Policy computes its own. It is served until the time the controller stamped when storing it: a staleness budget past its last computation for a live identity, the retention window for a Departed or Conflicted one. Applying it (resizing, evicting, injecting) is a separate step that recommend-only, OnCreate, a suppressed decrease, an eviction that would take a workload's last Ready pod, a namespace's quota without room or an hour outside its Policy's Maintenance windows can withhold; a change to limits alone, or a request increase too small to evict for, resizes pods in place or waits for their replacements, never evicting one; and applying never leaves a container's request above its limit: where it would, the limit is raised to the request.
_Avoid_: applied recommendation, current recommendation

**Variant**:
The Recommendation of a DaemonSet for one node size, computed like any Recommendation from the pods on nodes of that size. A pod gets the variant of its node's size, or the DaemonSet's all-nodes Recommendation while that size has none, and for a resource the variant holds no value for. A variant whose size has nodes and no data loses its values.
_Avoid_: per-node recommendation, size bucket

**Signal**:
An observed input that contributes one stage to a Recommendation: the CPU and memory usage of the busiest replica and its surge, which set the requests, recent OOM kills, which can only raise the memory request and excuse a Too young identity, and the limit a container was capped at, which raises its limit. A signal's stage shapes either a request or a limit; the capped signal's shapes the limit where the Policy's limit strategy keeps it, and the request where the limit is derived from it. Of the signals that set a request, the highest contribution wins, usage on a tie; one that adjusts a request or shapes a limit can only raise it. An identity whose usage or surge cannot be read gets no Recommendation; one whose OOM kills or caps cannot be read is recommended without them.
_Avoid_: metric, input (when one source is meant)

**Surge**:
A rise of an identity's usage that stays: the level its busiest replica has held (CPU for 9 of the last 11 minutes among pods past their first 10 minutes, memory at once), kept as a signal that sets the request for the hold, a day unless the Policy says otherwise. A resource the identity's autoscaler scales on has none. Where pods are resized in place, a container whose level is more than a fifth above the request its pods run with starts its Policy's pass within about a minute, once per level it reaches, instead of waiting for the reconcile interval.
_Avoid_: burst, spike (a spike is what a surge is not)

**Capped**:
A container whose usage is at its limit: CPU at 95% of it for 4 of the last 5 minutes, or a working set at 90% of its memory limit. What it was capped at is its limit then. A capped container's limit is raised to 1.2 times the highest limit it was capped at in the last 24 hours, by a stage that never contributes more than twice what it starts from, unless the Policy says to ignore caps. Where pods are resized in place, a container capped at the limit its pods run with starts its Policy's pass within about a minute, once per limit it is capped at. A container without a limit is never capped.
_Avoid_: throttled (a container can be throttled far below its limit), pressure

**Trace**:
The record of how a Recommendation was derived: for each container and resource, the stages that ran, in order, each with its value and its own facts — on the request (each signal's contribution, headroom, min/max clamp, autoscaler coordination and its factors, the fit to the largest node the pod can land on, the bound of the namespace's LimitRanges, the rounding to integer CPU a Policy asks for), then on the limit (the Policy's limit strategy, any signal that raises the limit, the bound of the namespace's LimitRanges, and the guard that raises a limit below the request to the request). Stored in the WorkloadRecommendation with the Recommendation it explains, never on its own.
_Avoid_: breakdown, explanation, debug info

**Running resources**:
The requests and limits a pod is actually running with: what the kubelet enacted, which lags the pod's spec while a resize is staged.

**Simulation**:
A recommendation recomputed on demand by the dashboard: the computation the controller would run for an identity, from its governing Policy's settings or another Policy's, with any what-if changes merged in. With none, it differs from the controller's only by the OOM kills the controller has seen live and Prometheus does not hold yet. Its history is the same computation at each past instant of a range, request and limit, from what every signal read as of that instant; only what has no history, the autoscaler it coordinates with, the nodes it is fitted to, the LimitRanges of its namespace and the containers' own requests and limits, is today's. It is never what gets applied.
_Avoid_: preview, dry-run (dry-run means recommend-only)

### Health

**Risk state**:
The single most actionable condition of an identity, in this precedence: Conflicted, then Blocked, then At risk, then Drifted, then Safe.

**Blocked**:
The controller's last attempt to apply an identity's Recommendation to one of its members failed, and none has succeeded since. A transient failure is retried with a backoff that grows with each consecutive transient failure; a permanent one (forbidden, invalid, a member the controller refuses to apply to) every reconcile, until something outside the controller fixes it. A member left alone because its Recommendation could not be stored for the webhook has failed too, and so has one with a stale pod the controller will not evict because replacements are not arriving healthy: the replacement of an evicted pod was not created or did not become Ready, a pod already running the Recommendation, on a node that is Ready, crash-loops or has long not been Ready, or the member has fewer live pods than it wants while none of its pods is terminating. That failure is transient. One Blocked member is enough to block the identity, and a Policy with a Blocked identity is not Ready.

**Withheld**:
A change to a pod that a pass chose not to make, for a reason it names: the pod is its workload's last Ready one, its namespace's quota has no room for what it would become, or no Maintenance window of its Policy allows it at this hour. For that last reason it can be part of a pod's change, the rest being applied. What is withheld stays as it is and, when a request differs, the identity is Drifted; nothing failed.
_Avoid_: skipped, blocked (Blocked is a failure)

**Maintenance window**:
Hours of the week for which a Policy states how far applying a Recommendation may disturb its workloads: everything, only the in-place resizes that restart no container, or only the increases among those. Outside all of its windows nothing is applied to a running pod; a Policy with none applies at any time. Pods being created are not concerned.
_Avoid_: eviction window, schedule

**OOM kill**:
A container the kernel terminated for exceeding its memory limit, counted once, when it is first seen: as a restart whose last termination was OOMKilled, or, for a container that will not restart, as its OOMKilled termination. Every reader (the OOM floor, At risk, the chart markers, the OOM watcher) counts the same kills, and a kill stops counting 24 hours after it happened, whatever the container does since. A capped container has its limit raised before a kill where its working set rises slowly enough to be read.
_Avoid_: OOM event, OOM (alone)

**At risk**:
An identity with an OOM kill in the last 24 hours.

**Drifted**:
An identity with pods whose running resources differ from its Recommendation, for a DaemonSet's pod the variant of its node's size, by more than its Policy tolerates; a decrease the Policy suppresses, an increase too small to evict for, or a change to limits alone that waits for the pods' replacements, is not drift.
