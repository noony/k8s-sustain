# 20. A request follows a sustained rise and holds it for a day

- **Status:** Accepted
- **Date:** 2026-12-27

## Context

A request is set from a percentile of usage over a long window: p95 over 168h by default. A rise that stays moves that percentile only once the new level fills 5% of the window, 8.4 hours later. Until then the workload's pods use more than they request.

- **A request is what a pod is scheduled with.** A pod using twice its request is placed, and counted against its node, as if it used half of what it does. The node fills, CPU is shared by request and the pod that rose gets the smallest share of it, and memory above the request is the first reclaimed under pressure.
- **Following the rise has become cheap.** Where pods are resized in place, a raised request costs no restart. The eight hours bought stability when every change was an eviction.
- **Not every rise is one to follow.** A cron, a cache warm-up or a collection burst lasts minutes and comes back; a pod's first minutes are start-up work. A request that followed them would be sized for what the workload does least of the time.

## Decision

**A second base signal, the surge, reads the level the busiest replica has held, and keeps it in the request for a hold of one day.**

1. **What a surge reads is a level held, not a spike and not a start.**
    - **CPU.** Two recording rules, in the group of the busiest-replica rules, each after the rule it reads, each with a per-node-size form.
        - `k8s_sustain:workload_max_started_pod_cpu:cores` is the busiest replica among the pods past their start: those whose container already had a CPU rate recorded 10 minutes earlier. The age comes from the rate rule matched with itself, so no new series is scraped. The 10 minutes back are read over a range of 5 minutes, so a gap in the samples there drops no pod.
        - `k8s_sustain:workload_held_pod_cpu:cores` is the third-lowest of the last eleven one-minute values of that rule: the level held for 9 of the last 11 minutes. A spike of up to 8 minutes does not raise it, up to 2 minutes of dip or gap do not lower it, and a step or a ramp is read 9 minutes after it. A missing minute counts as a minute not held: with ten samples the rule reads between the two lowest, with nine the lowest, and with fewer it reads nothing.
    - **Memory.** `k8s_sustain:workload_max_pod_memory:bytes` as it is, start included. A working set is a level already, and one a container reaches at its start is one it needs.
    - **Why "held" is the rule's and not the hold's.** A percentile over the hold in place of its max would tie the time to react to the length of the hold. And whatever else reads the rule to react to a rise ignores the same spikes the signal does.
2. **The hold.** The signal's value is the highest reading of the last `surgeHold`: `max_over_time(<rule>[hold])`. `surgeHold` is a setting of each resource's request, `24h` by default, `"0"` to turn the signal off, never read as longer than the resource's window.
3. **A base signal, combined by max.** The surge is listed after usage, so the higher of the percentile and the surge sets the request and a tie goes to the percentile. It never justifies a request on its own: a resource without a usage percentile is still one the pass has no data for (0017). An identity whose surge cannot be read fails its fetch, as for usage: computed without it, a failed read would look like the end of a surge and lower every request it raised, for one pass.
4. **An autoscaled resource gets none.** The signal contributes nothing for a resource the identity's autoscaler targets on `averageUtilization`, whether or not the Policy coordinates with it. The autoscaler is the answer to that rise, and a higher request lowers the utilization it scales on. An autoscaler at its maximum is no exception: a contribution made only then would lower the utilization the autoscaler reads, the autoscaler would scale in, the contribution would end and the request fall back, in a loop.
5. **Nothing is stored, nothing decays.** The value is read from Prometheus at the instant computed as of. `Compute` stays a function of its inputs, and a Simulation and its history get the signal with no code of their own. When the hold has passed the contribution ends in one step, and the downsize threshold filters the decrease as any other.

The trace gains a `surge` stage with two facts: `hold`, the hold read, and `determined`, whether the surge set the final request. A DaemonSet's variants each read the surge of their node size (0016).

## Consequences

- A daily peak of 9 minutes or more stays reserved all day. p95 over 7 days left 72 minutes a day above the request; the level held in the last 24 hours leaves none.
- A one-off rise is released a day later, in one step.
- A rise takes 9 minutes to count, and about 19 on a pod that just started. A rollout that replaces every pod within 10 minutes leaves nothing to read until then.
- A spike of up to 8 minutes is never read as a surge, nor is a pod's start-up CPU. Pods that live under 10 minutes get no CPU surge and keep the percentile alone.
- A container restarted inside its pod, and a pod replaced under the same name, carry on the series the age is read from: their start is not left out.
- A memory request is never below the highest working set of the last hold, whatever its percentile.
- An autoscaled resource gets no surge, also when its autoscaler is at its maximum. Reading that case needs the replica count as a series over the hold.
- On a cluster without in-place resize, a raise is an eviction.
- A pass reads one more sample per container and minute of the hold, per resource: 1,440 at the default.
- The CPU rule's reading depends on the order of the rules in their group. A fixture holds each count of samples to its branch.

## Rejected

- **The busiest hour's percentile, maxed over the whole window with a half-life.** It reserves a one-off rise for a week, and needs a subquery per pass.
- **A hold of one hour.** A workload with a daily peak would be resized twice a day, up at the hours its nodes are fullest.
- **State kept in the WorkloadRecommendation**, a raised value and the time it was raised. A Simulation could not reproduce it, and `Compute` would read what it wrote.
- **A pod's age from `kube_pod_start_time`.** One more series to keep, and to ask of users who bring their own Prometheus, for what the usage rule already tells.
- **A contribution while the autoscaler is at its maximum.** The loop of point 4.
- **4 of 5 minutes.** A daily cron of 5 minutes became a reservation for the day.
- **A percentile over the hold in place of its max.** The time to react would follow `surgeHold`.
