# 11. A deferred resize is given a deadline

- **Status:** Accepted
- **Date:** 2026-11-28
- **Refined by:** [ADR 0012](0012-a-small-request-increase-never-evicts-a-pod.md) — a staged resize that raises a request by less than the upsize threshold makes a pod neither stale nor evicted

## Context

On a cluster with in-place resize the apply step submits a Recommendation to a running pod through the `pods/resize` subresource, and the kubelet answers with a verdict: it enacts the resize, reports it `Infeasible` (the node can never offer it), reports an `Error` while actuating it, or reports it `Deferred` (the node has no room for it yet). An `Infeasible` or `Error` resize of a request fell back to eviction, for the kinds that evict. A `Deferred` one was left to the kubelet with no limit in time: on a node that stays full, a request increase a workload needs could wait for the pod's whole life.

Nothing showed that wait. Whether a pod was stale was read from its spec, and once a resize is submitted the spec carries the Recommendation, whatever the kubelet did with it. So a pod whose resize of a request was staged and not enacted was not stale: it was left out of `k8s_sustain_workload_stale_pods` and its identity read Safe, not Drifted. That covered a `Deferred` resize, an `Infeasible` or `Error` one on an in-place-only kind, and one whose fallback eviction was withheld by a PodDisruptionBudget or `safe-to-evict: "false"`. The same reading made such a pod count as already running the Recommendation for the eviction gate, so its crash loop held back every eviction as if the Recommendation had caused it.

## Decision

**A pod is stale by what it runs, and a request increase the kubelet defers is waited for only so long.**

- A pod is stale when a request it runs differs from the Recommendation beyond the Policy's downsize tolerance: its spec differs, or its spec matches and the kubelet reports a pending verdict (`Deferred`, `Infeasible`) or an `Error` on a staged resize that changes a request, which the resources the kubelet reports it enacted tell. A resize in progress with no verdict is not stale, and a staged resize of limits alone never is (ADR 0009). The one predicate of `internal/workload` still decides it: what a pass applies, the stale count and the eviction gate all read the same plan. A pod with no verdict that a pass resizes counts as fixed for that pass; one already waiting on the kubelet for a request stays stale through a new resize, until the kubelet enacts something.
- When the staged resize raises a request and has been `Deferred` for longer than `--resize-deferred-timeout` (default 5m), the pod is treated as `Infeasible`: a kind that evicts evicts it through the eviction gate, so the scheduler can place the replacement on a node with room. A staged resize that raises no request is left to the kubelet for as long as it takes, and so is one in a container whose enacted resources are not reported, since nothing shows it raises a request.
- The verdict counts whether or not the Recommendation has moved since it was given. Increases always apply, so on a sizeable workload the Recommendation differs from the spec by a millicore at most passes: a verdict read only when a pass has nothing to submit would never be read, and the pod would be resubmitted for ever, neither stale nor evicted. So once the staged resize is given up on (`Infeasible`, `Error`, or a `Deferred` increase past the deadline), a Recommendation that asks, for every request the staged resize raised, at least the staged value is not submitted: it cannot fare better than the resize the kubelet already refused or deferred, and the pod is evicted, or left where its kind is never evicted. A Recommendation that asks less for such a request is submitted, since a lower request may fit. Before the deadline a changed Recommendation is submitted as well.
- How long a resize has been deferred is the kubelet's own account: now minus the `lastTransitionTime` of the pod's `PodResizePending` condition. The controller keeps no state for it. The kubelet keeps that time while the reason stays the same, so it survives the kubelet re-evaluating a deferred resize and a newer resize that is deferred too. It starts again when the reason changes, when the staged resize is reverted to what the pod runs, and when the kubelet restarts.
- The deadline is judged on the pod as it is when its turn comes. A pass evicts one pod at a time and waits for each replacement, and an eviction frees room on the node, so the kubelet may enact meanwhile the resize it deferred on the pods that remain. After each wait the pass reads those pods again: one whose resize was enacted is left alone and is not stale, and only one still deferred past the deadline is evicted in turn.
- In-place-only kinds are never evicted for it. Their pod stays stale, so the identity is Drifted and the wait is visible.
- The deadline is a controller flag, not a Policy field: how long a full node is tolerated is a property of the cluster. It is checked once per pass.

## Consequences

- A pod the kubelet might still have resized is evicted once the deadline has passed. The eviction is disruptive where the resize would not have been; the deadline is the price of not waiting forever on a full node.
- A pod whose staged resize of a request has not landed is Drifted, and counts in `k8s_sustain_workload_stale_pods`, until the kubelet enacts it or the pod is replaced. Identities that read Safe while they waited now show the wait.
- In-place-only kinds stay Drifted until the kubelet enacts the resize or the pod ends: nothing else can correct them.
- A pod that crash-loops before the kubelet enacted its resize no longer holds back evictions: it is not evidence against a Recommendation it does not run.
- A kubelet restart delays the eviction by one deadline, and the effective delay is the deadline rounded up to a pass.
- The eviction still goes through every safeguard: a PodDisruptionBudget, `safe-to-evict: "false"` or the gate can withhold it, and the pod then stays stale.
