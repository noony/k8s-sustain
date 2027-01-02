# 24. A Policy says when its pods may be disturbed

- **Status:** Accepted
- **Date:** 2027-01-01

## Context

Applying a Recommendation to a running pod can disturb it: an eviction replaces it, and an in-place resize restarts a container whose `resizePolicy` says `RestartContainer` for a resource it changes. Many teams accept that at some hours only. Without a way to say so, `Ongoing` is not turned on for their workloads.

## Decision

**A Policy lists windows of the week, and each says what may be applied to running pods while it is open. Outside all of them nothing is.**

- **Three levels, in order**: `Everything`, `ResizeInPlace` (the resizes that restart no container), `IncreaseInPlace` (the increases among those). When several windows are open the one that allows the most wins: a window only ever adds to what is allowed.
- **Creation is not concerned.** The webhook injects at any time: the pod is starting anyway.
- **Resizes are held per container and resource.** A container that restarts for its memory still gets its CPU. A decrease is one from what the container runs, not only from a resize the kubelet could not enact.
- **Held is still drift.** The hold reduces what is submitted, not what the pod is judged by. The pod is Withheld with the reason `maintenance`, its identity Drifted, its Policy Ready.
- **No exception**, not for an OOM-killed pod either. A window is a promise to the people who own the pods, and is worth what its exceptions leave of it.
- **Judged at each change.** A pass that runs when a window closes finishes the wait it is in and starts nothing more.
- **A pass starts when more is allowed than just before**, whether or not the last one is known to have held a change: one that failed, or could not list its workloads, cannot tell. One that could not list them while a window is open is run again after 30 seconds.
- **A time zone that does not exist opens no window**, and the Policy is not Ready: the hours asked for are unknown, and no guess at them is safe.

## Consequences

- On a cluster without in-place resize a workload is right-sized only inside a window that allows everything, and shows as Drifted meanwhile.
- With no window open a workload stays under-reserved through a rise, and keeps its memory limit after an OOM kill. An increase the kubelet deferred can wait hours. The docs give the window that avoids it: always open, `IncreaseInPlace`.
- While only `IncreaseInPlace` is allowed requests only climb. They come down at the hours that allow a decrease.
- A window shorter than a pass with many pods to replace leaves the rest for the next one.
- A resize that restarts a container, submitted inside a window and deferred by the kubelet, can be enacted after the window closes.

## Rejected

- **Windows on evictions alone**, under `update.eviction`. A resize can restart a container too.
- **A setting for the time outside the windows.** A window that is always open says the same with one concept less.
- **Always allowing the increases that restart nothing.** Windows that let changes through are not what was asked for.
- **The strictest of overlapping windows winning.** A window opened for maintenance could be cancelled by another.
- **Cron expressions.** They give a start and not an interval, in a second syntax to validate.
- **A flag for the whole controller.** The hours belong to the workloads, and a Policy is what groups them.
