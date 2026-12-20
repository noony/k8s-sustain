# Deployments, StatefulSets & DaemonSets

k8s-sustain right-sizes Deployments, StatefulSets and DaemonSets through the same code path: the webhook injects the recommendation into every new pod, and in `Ongoing` mode the controller also brings running pods up to date. The workload spec is never patched.

## Opt in

Annotate the workload as shown in the [Quick Start](../getting-started/quick-start.md#3-opt-in-a-deployment), then enable the kinds on a Policy:

```yaml
apiVersion: k8s.sustain.io/v1alpha1
kind: Policy
metadata:
  name: web-rightsizing
spec:
  rightSizing:
    update:
      types:
        deployment: Ongoing
        statefulSet: Ongoing
        daemonSet: Ongoing
    resourcesConfigs:
      cpu:
        window: 168h
        requests: { percentile: 95, headroom: 10 }
        limits:   { keepLimitRequestRatio: true }
      memory:
        window: 168h
        requests: { percentile: 95, headroom: 20 }
        limits:   { keepLimitRequestRatio: true }
```

Both the annotation and the Policy's selector must match the workload — the selector its pod template's labels — see [Resolution order](../reference/annotation.md#resolution-order).

## What happens on each reconcile

Every `--reconcile-interval` (default `5m`) the controller recomputes the recommendation and, in `Ongoing` mode, updates the pods that are not yet running it:

- Running pods are resized in place where the cluster supports it, otherwise evicted so the webhook sizes the replacement — see [Version matrix](../concepts/in-place-updates.md#version-matrix) and [Eviction fallback](../concepts/in-place-updates.md#eviction-fallback).
- Evictions go one pod at a time and respect PDBs and the other [eviction safeguards](../concepts/update-modes.md#eviction-safeguards). A workload's last Ready pod is not evicted: a single-replica workload that cannot be resized in place keeps its pod and shows as Drifted, unless the Policy sets `eviction.lastReadyPod: Evict`.
- Small changes do not disturb a pod: a decrease below the [downsize threshold](../concepts/update-modes.md#downsize-and-upsize-thresholds) is not applied, and a request increase below the upsize threshold is resized in place where the pod can be, and never evicts it.

`OnCreate` skips the recycling step: running pods keep their resources until the next rollout. To check the result, see [Verifying applied resources](../concepts/update-modes.md#verifying-applied-resources).

## Pods with exclusive CPUs

On nodes whose kubelet runs the static CPU manager policy, a container gets exclusive cores only while its pod is Guaranteed and its CPU request is a whole number of CPUs equal to its CPU limit. A workload declared that way:

```yaml
resources:
  requests: { cpu: "2", memory: 4Gi }
  limits:   { cpu: "2", memory: 4Gi }
```

loses its cores at its next start once its CPU request is recommended at `1870m`, even though the pod stays Guaranteed. Give such workloads a Policy that keeps integer CPU:

```yaml
apiVersion: k8s.sustain.io/v1alpha1
kind: Policy
metadata:
  name: exclusive-cpus
spec:
  rightSizing:
    keepIntegerCPU: true
    update:
      types:
        deployment: Ongoing
        statefulSet: Ongoing
    resourcesConfigs:
      cpu:
        requests: { percentile: 95, headroom: 10 }
        limits:   { keepLimitRequestRatio: true }
      memory:
        requests: { percentile: 100, headroom: 20 }
        limits:   { keepLimitRequestRatio: true }
```

- `keepIntegerCPU` rounds the CPU request of each container declaring integer CPU up to the next integer CPU: `1870m` becomes `2`, `2100m` becomes `3`, and nothing goes below `1`. It rounds down instead of passing `maxAllowed`, the node the pod is fitted to or a LimitRange's `max`, but never below what the container uses: `2280m` made of `1900m` of usage and its headroom becomes `2` under `maxAllowed: 2500m`, while `2100m` of usage stays `2100m`, and that container runs in the shared pool until a bound moves. Leave `maxAllowed` and the nodes room for the next whole CPU above the usage you expect.
- `keepLimitRequestRatio` on both resources keeps every limit equal to its request for a container declared with a ratio of 1, so the pod stays Guaranteed, and leaves the other containers their own ratio. `equalsToRequest` does the same for every container the Policy manages. The Policy is rejected with any other CPU limit strategy.
- A container with a fractional CPU request, or a request below its limit, is sized as usual: it runs in the shared pool either way.

The pod's other containers decide with it whether the pod is Guaranteed: a sidecar declared with a request below its limit makes the pod Burstable, and no container of it gets exclusive cores, whatever this Policy does. CPU can then only be right-sized in whole cores for these containers; that is the cost of the exclusive cores. See [Integer CPU](../concepts/recommendation-pipeline.md#integer-cpu).

## Notes

- **Keeping existing requests.** There is no per-container pinning. `requests.keepRequest: true` on `cpu` or `memory` leaves that request untouched on every container the Policy manages; use a separate Policy for workloads that need it. See the [Policy reference](../reference/policy.md).
- **Combining with HPA.** Recommendations are computed from the busiest replica's per-pod percentile (`max by` across pods), which is invariant to replica count, so HPA scale-out does not perturb the recommendation. To shape requests so the HPA's utilization target stays meaningful, enable [Autoscaler Coordination](../concepts/autoscaler-coordination.md). See also the [KEDA guide](keda.md).
- **DaemonSets and `updateStrategy: OnDelete`.** Evicting a pod deletes it, so the DaemonSet controller recreates it with the webhook-injected resources, whichever update strategy is set.
- **DaemonSets across node sizes.** A DaemonSet is also computed once per node size, from its pods on nodes of that size, and each pod is injected and resized with the values of its own node's size: `kubectl get wlrec daemonset-<name> -o yaml` shows them under `status.variants`, next to the value over all its nodes, which a pod gets while its node's size is not trusted yet or cannot be told. A size is trusted once the DaemonSet has had data for it for 4 hours, or for the Policy's longest window when that is shorter. Pods of one DaemonSet on nodes of different sizes therefore run different requests. Compare the two to see what the largest nodes' pods used to cost the small ones. `daemonSetSizing: AllNodes` on the Policy gives every pod the value over all nodes. See [DaemonSets and node sizes](../concepts/recommendation-pipeline.md#variants).
- **Node agents.** Log shippers, CNI plugins and node exporters run on every node and are disruptive to OOM-kill; use a higher percentile (p99) and generous memory headroom for them.
- **Headroom suggestions.**

  | Workload type | CPU headroom | Memory headroom |
  |---------------|-------------|----------------|
  | Web/API servers | 10–20% | 20–30% |
  | Batch workers | 5–10% | 10–15% |
  | Memory-intensive | 5% | 30–50% |
  | CPU-burst workloads | 20–30% | 10% |
  | Node agents (DaemonSets) | 15% | 25%+ |
