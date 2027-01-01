# 21. A container capped at its limit gets a higher one, at most doubled

- **Status:** Accepted
- **Date:** 2026-12-28

## Context

Every signal that sizes a request reads usage, and usage cannot be read past a limit.

- **A container held at its limit stops rising there.** Its CPU is throttled and its working set is killed, so the percentile and the surge (0020) read the limit, never what the container would use above it.
- **The OOM floor reacts only after a kill.** It lifts a killed container's memory above the limit it was killed at. Nothing does the same for CPU, and nothing acts before the kill.
- **With no headroom, a request rises to the limit and stays there.** Headroom defaults to 0 and the default limit strategy keeps the limit the container declares. The guard (0005) raises a kept limit only when the request exceeds it, which a request read from usage under that limit never does.

## Decision

**A container capped at its limit has that limit raised to 1.2 times what it was capped at, by a stage that never contributes more than twice what it starts from.**

1. **Capped is usage at the limit, for both resources.**
    - **CPU.** The container's one-minute rate is at 95% or more of its limit in 4 of the last 5 minutes. A container held by its quota reads within a few percent of it. This is sooner than the 9 of 11 minutes the surge asks of a level, on purpose: a container at its limit is already slowed, so it is read at once, and the two tests are not meant to agree.
    - **Memory.** The working set is at 90% or more of the limit, at once. What is left is the margin before a kill.
    - **Throttling is not read.** A container that runs more threads than its limit has cores is throttled far below its limit. A limit 1.2 times higher does not end that, and under a derived limit it would raise the request of a container that uses half of it.
    - Both thresholds live in the recording rules, in a group of their own, `k8s_sustain.capped`. The CPU rule counts the minutes of a rule recorded before it in the same group, never a cAdvisor counter under a subquery, and a minute with nothing recorded counts as one not at the limit.
2. **What a container is capped at is its limit then.**
    - **Memory:** the limit applied to the container, `container_spec_memory_limit_bytes`, as the OOM floor reads it.
    - **CPU:** the limit its pod declares, `kube_pod_container_resource_limits`: no series the chart keeps holds the CPU quota. It cannot compound on our own raise. Between the raise and the kubelet applying it, usage is still held at the old limit, 83% of the new one, so the container does not read as capped at the new limit. Only a raise of under 5% does, and point 4 bounds what follows.
    - A container with no limit is never capped.
    - The rules record a limit only while the container is capped at it, and a 24h rule keeps the highest. The signal reads that one as an instant vector, as the OOM floor reads its own.
3. **The target is the capped-at limit times 1.20**, the factor of the OOM floor: one constant for both.
4. **How the limit gets there depends on the limit strategy**, because a limit derived from the request cannot move alone. Each strategy says by what ratio its limit follows the request, or that it does not, and the stage reads that, never the strategy's name.

    | Strategy | What the stage does |
    |---|---|
    | `keepLimit`, the default, and `keepLimitRequestRatio` with no ratio to take | Limit adjuster: the limit is raised, the request untouched |
    | `equalsToRequest`, `requestsLimitsRatio`, `keepLimitRequestRatio` | Request adjuster: the request is floored at the target over the ratio, before headroom, so the derived limit reaches the target and a Guaranteed pod stays Guaranteed |
    | `noLimit` | Nothing |

    One module holds both stages, one instance per resource, fetched once. A signal may name a slot on each side of the chain, and it runs on one of them.
5. **At most doubled.** The stage never contributes more than twice what it starts from: the limit the strategy set on the limit side, what the base signals set on the request side. A workload that uses whatever it is given, a busy loop or a runtime that sizes its heap to the limit, is capped at any limit; without a ceiling each raise would call for the next. Every adjuster is handed the value it starts from, and the stage holds its own ceiling from it: the chain knows nothing of ceilings, and no signal recomputes a strategy or a base signal.

Around these:

- **A Policy can turn it off** per resource, `limits.whenCapped: Ignore`. The default is `Raise`.
- **Best effort**, as the OOM floor: an identity is computed without a signal that cannot be read. A cap justifies no request on its own and excuses no identity's age.
- **An autoscaled resource's request is not raised**, for the reason it gets no surge (0020). A limit the container keeps still is.
- **The raise yields to the node.** It is what the container may need, not what it was seen to use, so it stays out of the floor the node fit and the rounding to integer CPU never go below (0014): a pod is still fitted to a node that holds what it uses.
- **The surge watcher starts the pass** for a container capped now whose target is above the limit its pods run with. Its level is the limit it is capped at, so it starts another pass only when capped at a limit more than 10% higher, which every raise is and a limit the guard moved by a millicore is not.
- **The trace** gains a `capped` stage on the side it ran, with the facts `cappedAtLimit` and, when the ceiling held it, `bounded: ceiling`. A DaemonSet's variants each read the caps of their node size (0016).

## Consequences

- A kept limit is raised on evidence. 0005 raised it only to a request that outgrew it; this raises it for a container that reached it.
- Nothing more is scraped: the rules read series the chart already keeps.
- A container throttled below its limit is not raised.
- A kept limit that its container fills at every step stops at twice the limit it declares: 1 CPU goes to 1200m, 1440m, 1728m, then 2.
- Under a derived limit the ceiling is on what the base signals set, and those follow usage into each raise. A workload that fills any limit is then bounded by `maxAllowed`, the node fit and the namespace's LimitRanges, like any request.
- The raise ends 24 hours after the container was last capped. A container capped again is raised again. Once a raise of a kept limit has ended the Recommendation sets no limit: running pods keep theirs, new pods get their template's.
- Under `equalsToRequest` with no headroom the request sits at the held peak, so each peak reads as capped and the container runs 20% above its peak most days.
- A working set that climbs past 90% of its limit between two evaluations and is killed in the same minute is not read in time. The OOM floor remains the answer to that kill.
- A resource whose request the Policy keeps is not sized, so its limit is not raised either.
- A raise of a kept limit changes limits alone: it is resized in place or waits for the pod's replacement, and never evicts (0009).
- The CPU rule's reading depends on the order of the rules in their group. A fixture holds each count of minutes to its outcome.

## Rejected

- **The share of throttled CFS periods as the CPU test.** A container throttled far below its limit would be raised for nothing, and it costs four more cAdvisor series per container to keep, and to ask of users who bring their own Prometheus.
- **Flooring the request for a kept limit.** It would reserve CPU the container was never short of: what it lacked was room under its limit.
- **An unbounded ratchet.** A workload that fills any limit would be raised at every pass.
- **9 of 11 minutes, as the surge.** A container at its limit is slowed for all of them.
- **Counting the raise in the node fit's floor.** A raise no node holds would leave the pod unfitted, and its replacement Pending, for capacity it was never seen to use.
