# 23. A change the namespace's quota has no room for is withheld

- **Status:** Accepted
- **Date:** 2027-01-01

## Context

The apiserver judges a pod against its namespace's ResourceQuotas when it is created, as the webhook left it, and again when it is resized. Nothing in the operator read a quota, so:

- the webhook could turn a pod its namespace had room for, as declared, into one it did not, and the pod was refused;
- an eviction could take a pod whose replacement was then refused: the workload stayed one pod short, and Blocked (the eviction gate kept it at one);
- an in-place resize past the quota was refused on every pass, and reported as a permanent failure.

Two facts of the apiserver shape what a check can say. A terminating pod is charged until it is gone, or its grace period has run out. And a resize is charged only what it adds, so one that only lowers a pod is never refused, while a creation is charged whole.

## Decision

**What the quotas have no room for is not attempted. It is withheld, by name, and nothing failed.**

- **The Recommendation is not lowered.** It says what the workload needs. A quota is shared by a namespace and moves with every pod of it: it gives no bound a computation could hold an identity to. A Simulation reads no quota either.
- **One module judges, `internal/quota`**, by the apiserver's own rule: the scopes that select a pod, what it is charged, what each operation asks. It counts CPU and memory alone, the only resources a Recommendation changes.
- **The webhook** injects only when the quotas have room for the pod as injected. Otherwise the pod is admitted as it is declared. That is what makes the rest safe: whatever a pass got wrong, a replacement comes up.
- **An in-place resize** is submitted only with room for what it adds. A refusal of the apiserver that names a quota, another pod having taken the room, is read the same way. Neither falls back to an eviction, whose replacement would not fit either.
- **An eviction** is created only when the replacement fits with the Recommendation once the evicted pod is gone. A replacement can be created before that: a Deployment's or a Rollout's comes while the evicted pod terminates, and any kind's can come before the quota controller has lowered the usage of a pod that is gone. So one more case is withheld, for every kind: the quotas have room, beside the pod being evicted, for the replacement as declared and not as recommended. What it declares is its template's, completed with the namespace's LimitRange defaults, never what the evicted pod runs. The webhook would admit it on its template, and the next pass would evict it again, for ever. With room for neither, the apiserver refuses the replacement until the evicted pod is gone, and it then comes up on the Recommendation.
- **All or nothing per request to the apiserver.** Whether a quota selects a pod depends on its QoS class, so on both of its resources. A pod's regular containers and its sidecars are resized by two requests, each judged on its own: a sidecar's decrease must not wait for the room it would free.
- **Read at each judgment**, from the informer cache. Quotas that cannot be read within 2 seconds hold nothing back: the apiserver judges in any case.
- **Withheld is a result, not an error.** An apply names the pods it withheld a change from, by reason, the last Ready pod (ADR 0013) being another one. The pod stays stale and its identity Drifted, the Policy stays Ready, and no event is emitted, since it would repeat every pass. A series counts the pods by reason, and the dashboard shows it.

## Consequences

- In a namespace at its quota an increase waits until the quota is raised or other pods leave room, and shows as Drifted with its reason.
- Decreases in place still apply, and the room they free serves the increases of later passes, once the kubelet has enacted them.
- A decrease that needs an eviction, in a namespace over its quota, waits too: a replacement is charged whole, so the apiserver would refuse even a smaller pod.
- A workload whose namespace has room for a pod as declared but not as recommended, beside the ones it runs, is not recycled by evictions, although the Recommendation would fit once the evicted pod is gone.
- Two pods judged at the same moment can both be let through. The apiserver then refuses one: a resize reads that as withheld, and a replacement is created again by its controller and judged again by the webhook.
- A new pod in a full namespace starts on its template, where it used to be refused. It is stale from the start.
- A Recommendation is not a promise that its namespace can hold it.

## Rejected

- **Bounding the Recommendation by the quota.** It would no longer say what the workload needs, and each identity's would move with every other pod of the namespace.
- **Sharing the room between a namespace's identities.** It needs an order between them that nobody stated.
- **Injecting one resource and not the other.** See all or nothing.
- **Requiring room for a whole second pod before an eviction.** A namespace at its quota could then never be right-sized by evictions, not even downwards.
- **Blocked.** Nothing failed, and one full namespace would make a whole Policy not Ready.
