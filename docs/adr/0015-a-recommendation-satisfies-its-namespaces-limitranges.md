# 15. A Recommendation satisfies its namespace's LimitRanges

- **Status:** Accepted
- **Date:** 2026-11-28

## Context

The apiserver's LimitRanger plugin acts on a pod twice. Before mutating webhooks run, it completes the pod's missing requests and limits with the namespace's defaults. After them, it validates every container against the `min`, `max` and `maxLimitRequestRatio` of every LimitRange of the namespace, and rejects the pod on a violation. A resize through `pods/resize` is completed and validated the same way.

Nothing in the chain read a LimitRange. The webhook injected a Recommendation computed from the Policy alone, and where it broke a LimitRange the pod was rejected at creation. The webhook failing open did not help: it had not failed. A resize toward such values was refused with a 403, which marks the member Blocked and is retried every pass without ever succeeding.

The defaults were invisible too. The chain sized the container as the identity declares it, so a container declaring no limit looked limitless to `keepLimit`, `keepLimitRequestRatio` and the guard, while the pod it becomes carries the namespace's default limit.

And LimitRanger runs again once a webhook has changed the pod. A limit the webhook removes is completed back from the namespace's default, which is the `max` when the LimitRange sets only a `max`. `noLimit` therefore cannot be honoured where the namespace defaults a limit, and the pod is rejected when the limit handed back is below the injected request.

## Decision

**A Recommendation satisfies the LimitRanges of its namespace, which win over everything the Policy asks.**

- **The bounds.** Only `type: Container` items count. Across the namespace's LimitRanges, the bounds of a resource are the highest `min`, the lowest `max` and the lowest `maxLimitRequestRatio`: a container must pass every one.
- **The chain sizes the container as the apiserver completes it.** Before the chain runs, each container's missing CPU and memory requests and limits are completed with the namespace's `defaultRequest` and `default`, on a copy. `keepLimit`, `keepLimitRequestRatio` and the guard then read what admission reads.
- **Differing defaults are never left to the pod.** When several LimitRanges default different limits for a resource, which one a container gets depends on the order the apiserver lists them in, which nothing fixes. The chain sizes a container that declares no limit with the lowest of them, and the Recommendation then sets that limit explicitly, as bounded by the stages below, instead of leaving it to the default: the pod is the same whichever LimitRange is applied first. Where the defaults agree, or a single LimitRange defaults one, the limit is left to the default. Differing default requests need no such rule: the Recommendation sets the request of every resource it recommends, so a default request never reaches the pod there. The chain reads the highest of them only where it reads a declared request: for the ratio `keepLimitRequestRatio` keeps, whose limit it sets, and for a container the node fit counts without sizing.
- **A stage closes the request side**, after the node fit: the request is raised to the `min` and capped at the `max`, and where the container keeps a limit a ratio applies to, raised to the lowest request the ratio admits under that limit. The stage wins over every one before it: `minAllowed`, `maxAllowed`, the OOM floor and the floor of the node fit.
- **A stage runs on the limit side**, after the limit adjusters and before the guard: a limit is capped at the `max` and at what the ratio admits over the request, and raised to the `min`. A limit the Policy removes stays removed only where the namespace asks for no limit and defaults none. Elsewhere it is set to the most permissive value the namespace admits: the `max` when there is one, otherwise the larger of the default limit and the request, and with a ratio no more than the ratio admits. A container that never declared a limit is treated the same where the namespace requires one.
- **On a ratio, the side that gives way is the one the Policy derives.** A kept limit holds and the request rises to meet it, so nothing gets less than it had. A derived limit is lowered to what the ratio admits.
- The guard still runs last and breaks no bound: the request is at most the `max`, and a limit equal to its request passes every ratio.
- The ratio is judged with the apiserver's own arithmetic, float64 on milli-values, since its rounding is what admits or rejects the pod.
- Each stage is traced only when it changed a value, with the bounds that moved it (`min`, `max`, `ratio`, `default` for a limit set from the default, `lowestDefault` for a kept limit set because the defaults differ). A request it changed was set by no signal.
- LimitRanges are read per namespace, once per pass or Simulation, by the controller and the dashboard. A read that fails leaves the namespace's identities unbounded, as a failed autoscaler read leaves one uncoordinated. LimitRanges have no history: a Simulation's history is bound by today's.

## Consequences

- A LimitRange overrides the Policy's own bounds and the OOM floor. A memory request the floor would raise above the namespace's `max` stays at the `max`, and the container may be killed again: the namespace forbids the request that would stop it. The trace shows the `limitRange` stage and the floor as not determining.
- `noLimit` yields a limit in a namespace that defaults one, sets a `max` or sets a ratio. A workload meant to run without a CPU limit needs a namespace that asks for none.
- A LimitRange's `min` or ratio can push a request back above what the largest node holds, since the stage runs after the node fit: the fit gives way, and the pod may stay unschedulable.
- The webhook reads no LimitRange. One created or tightened between two passes is honoured from the next pass on; until then a pod injected with the previous Recommendation can be rejected, and that is for the apply step to contain.
- `type: Pod` items, which bound the sum of a pod's containers, are not modelled. A pod one of them rejects is not prevented.
- In a namespace whose LimitRanges default different limits, `keepLimit` sets a limit on a container that declares none: the lowest default, where the Policy says to keep whatever the container has. Nothing else would make the pod the same on every admission.
- A resource whose request the Policy keeps (`keepRequest`), or that has no usage to recommend from, gets neither request nor limit from the Recommendation. Its pod carries what it declares and what the namespace defaults, exactly as without k8s-sustain, and whether the namespace admits that is not something the chain can change without setting a request the Policy says to keep.
- The controller and the dashboard read LimitRanges (`get`, `list`, `watch`). Nothing is ever written to one.
