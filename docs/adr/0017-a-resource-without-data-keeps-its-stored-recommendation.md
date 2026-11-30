# 17. A resource without data keeps its stored Recommendation

- **Status:** Accepted
- **Date:** 2026-11-30

## Context

A Recommendation is computed per container and per resource. A resource gets a value only when a signal justifies a request for it: a usage sample inside the Policy's window, or an OOM kill to anchor on. A pass can therefore have data for an identity's memory and none for its CPU, or for one container and not another.

What a pass without data does to the stored Recommendation depended on how much was missing:

- **Nothing at all for the identity:** the outcome is `NoData`, and the WorkloadRecommendation keeps its last Recommendation, which the webhook goes on injecting until `status.servableUntil`.
- **Nothing for one resource, or for one container:** the outcome is `Computed`, and the record replaced `status.containers` whole. The resource without data was simply absent from what replaced it, so its stored value was erased.

So the less data was missing, the more was lost. A finished Job showed it: its CPU samples left the window a few minutes before its memory samples, the pass in between recorded memory alone, and the Job's next run was admitted on its template's CPU beside the recommended memory. Any identity with no pod for longer than its window meets it on the way out (a CronJob that runs less often than its window, a workload scaled to zero), and so does a container that stops reporting one resource while the other continues.

A resource is also absent from a computation when the Policy keeps its request (`keepRequest`). That absence is a choice, not missing data, and the two must not be confused.

## Decision

**When a pass computes an identity and has no data for a resource of a container the identity still declares, that resource keeps its stored request and limit.** It is the rule a whole identity already follows under `NoData`, applied per resource.

- **"No data"** means no signal justified a request for the resource.
- **What does not retain:** a resource whose request the Policy keeps; a container the identity no longer declares; a stored Recommendation another Policy computed (`status.computedBy` differs from `spec.policy`, ADR 0003); a stored Recommendation past `status.servableUntil` (ADR 0008). The last two are the rules the stored value is served under: what would not be injected is not carried forward.
- **`recommender.Compute` says which resources had no data; `wlrcache.Record` retains.** Compute's result names, per container, the resources without data, kept ones excluded, for a container it recommends nothing else for too. Record builds the stored status from both: computed resources from the decision, resources without data from what the object holds. Compute stays free of stored state, and `wlrcache` stays the one owner of what a WorkloadRecommendation holds.
- **The outcome is unchanged:** `Computed` when at least one resource was computed, `NoData` when none was.
- **The trace says so.** A retained resource keeps the trace of its last computation, followed by one stage, `retained`, whose `since` fact is the instant of the first pass that retained it. A later pass that retains it again leaves `since` alone. When data returns the resource is computed and the stage is gone. A resource starting or ceasing to be retained is written at once, even when no value changed.
- **No time bound of its own.** A retained resource lasts as long as the object's Recommendation is servable. While another resource of the identity is still computed, each `Computed` record keeps moving `observedAt`, and so `servableUntil`; once nothing is computed, the outcome is `NoData` and the stamp stops moving, as for a whole identity.
- **A DaemonSet's variants follow the same rule,** each variant against its own stored values.

## Consequences

- A value can outlive the data it came from for as long as the object stays servable. With one resource of an identity still reporting, that is without limit: the CPU request of a container whose CPU series stopped stays at its last computed value until data returns, the Policy keeps the request, or the container is removed. The `retained` stage and its `since` are how an operator sees it.
- A Simulation does not retain: it shows what the settings compute now, so a resource without data has no value there. A Simulation and the stored Recommendation can therefore differ for a retained resource. The dashboard's detail page shows the stored Recommendation and marks a retained resource from its `retained` stage.
- The stages that judge a pod as a whole (the node fit and its floor, the rounding to integer CPU) sum what the pass computed. A retained resource is not in the sum, so a pod whose other container was just computed can be fitted as if the retained one requested what its template declares.
- A retained request and limit were computed together and are kept together, so the limit never falls below the request (ADR 0005) within a retained resource.
- The first pass of an adopting Policy retains nothing, like the first pass after the object stopped being servable: both start from what they compute.

## Rejected

- **Recording zero usage after a pod ends, so both resources leave the window together.** It would make the two series end at the same instant for a pod that finished, and do nothing for a container that stops reporting one resource, or for an identity whose windows differ per resource. It would also put samples in the window that no container produced, which the percentile then reads.
- **Retaining inside `Compute`, through a port onto the stored Recommendation.** Compute would read stored state to produce what is stored, a Simulation would need a way to turn that off, and the rules a stored value is served under (the Policy that computed it, `servableUntil`) would be judged in two places.
