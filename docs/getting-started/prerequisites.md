# Prerequisites

Cluster, tooling, and metrics requirements before installing k8s-sustain.

## Kubernetes

Kubernetes **1.30 or later**. The CRDs' CEL validation rules use the Kubernetes `quantity()` library, which older API servers reject when the CRD is applied. The Policy CRD's rules also rely on CRD validation ratcheting (`CRDValidationRatcheting`, on by default from 1.30): an update that leaves a field a rule rejects unchanged is still admitted, so a stored Policy can always be updated, its finalizer removed included.

Running pods are resized in place from 1.33; older clusters fall back to eviction. See the [version matrix](../concepts/in-place-updates.md#version-matrix).

## Helm

Helm 3.10+ is required to deploy the chart.

```bash
helm version
```

## Prometheus

k8s-sustain queries Prometheus for historical usage data. The chart bundles a [Prometheus](https://github.com/prometheus-community/helm-charts/tree/main/charts/prometheus) instance by default, or you can point it at an existing Prometheus.

If you bring your own Prometheus, make sure **kube-state-metrics** and **cAdvisor** metrics are scraped. The bundled Prometheus subchart restricts both jobs to an allowlist via `metric_relabel_configs` to keep TSDB cardinality low; bring-your-own deployments can do the same. [Signal contracts](../reference/recording-rules.md#signal-contracts) lists the series each recommendation signal computes from; the others below feed the dashboard.

It must be Prometheus **2.53 or later**, and with the Prometheus Operator, prometheus-operator **0.78 or later**: the CPU rate's rule group sets a `query_offset`, without which part of each container's CPU usage is in no recorded value. See the [CPU rate rule](../reference/recording-rules.md#k8s_sustaincontainer_cpu_usagerate1m).

From **kube-state-metrics**:

- `kube_pod_owner` — maps pods to their workload owner
- `kube_pod_annotations` — carries the `k8s.sustain.io/owner-name` annotation for [identity grouping](../guides/standalone-pods-and-grouping.md). kube-state-metrics only exports it when allowlisted: start it with `--metric-annotations-allowlist=pods=[k8s.sustain.io/owner-name]` (kube-state-metrics 2.2 or later; `metricAnnotationsAllowList: ["pods=[k8s.sustain.io/owner-name]"]` in its Helm chart). Without it, a pod using the override is mapped to its real owner, or not at all for a bare pod, and its usage never reaches the identity the controller groups it under
- `kube_job_owner` — resolves Job → CronJob
- `kube_replicaset_owner` — resolves ReplicaSet → Deployment (or Rollout)
- `kube_pod_container_resource_requests` / `kube_pod_container_resource_limits` — current CPU/memory requests and limits. The requests are also what the [surge watcher](../concepts/architecture.md#surge-watcher) holds a container's level against: without them it starts no pass, and a rise waits for the regular one. The CPU limit is what a container's usage is held against to read it as [capped](../concepts/recommendation-pipeline.md#capped): without it no CPU limit is raised
- `kube_pod_init_container_resource_requests` / `kube_pod_init_container_resource_limits` — same, for init and sidecar containers (kube-state-metrics reports init containers under these separate metric names)
- `kube_pod_container_status_restarts_total` / `kube_pod_container_status_last_terminated_reason` — OOM kills of containers that restart after them
- `kube_pod_container_status_terminated_reason` / `kube_pod_restart_policy` — OOM kills of containers that never restart (pods with `restartPolicy: Never`). Without them, those kills are not counted: no memory floor, no At risk state. See [`k8s_sustain:container_oom_kills`](../reference/recording-rules.md#k8s_sustaincontainer_oom_kills)
- `kube_node_status_allocatable` — cluster capacity for the headroom panels
- `kube_pod_info` / `kube_node_status_capacity` — the node each DaemonSet pod runs on and that node's CPU and memory capacity, from which the recording rules size a DaemonSet [per node size](../concepts/recommendation-pipeline.md#variants). Both must keep kube-state-metrics' own `node` label (`honor_labels: true`, as its `namespace` and `pod` labels already need). Without them every DaemonSet's pods get its one Recommendation over all its nodes, as any other workload's do, and the controller logs the DaemonSets it has no per-size data for. When the series stop arriving on a cluster that had them, a variant goes on being computed while its window still holds samples, then loses its values

From **cAdvisor**:

- `container_cpu_usage_seconds_total` — CPU usage per container. Scrape it at an interval under one minute: the [CPU rate rule](../reference/recording-rules.md#k8s_sustaincontainer_cpu_usagerate1m) takes the rate between the samples of two evaluations a minute apart, and at a longer interval each rate it records is an average over the whole scrape interval, which smooths shorter bursts
- `container_memory_working_set_bytes` — memory usage per container
- `container_memory_max_usage_bytes` (cgroup v1) / `container_memory_peak_working_set_bytes` (cgroup v2) — peak memory between scrapes
- `container_spec_memory_limit_bytes` — the memory limit of each container instance, whose last sample is the limit an OOM kill ended it at. Keep a label telling a restarted container's instances apart on it, such as cAdvisor's `id` (kube-prometheus-stack keeps it): a restarted container is a new cgroup, and without that label the [killed-at limit](../reference/recording-rules.md#k8s_sustaincontainer_oom_kill_limitbytes) is recorded only for containers that never restart. It is also the limit a working set is held against to read a container as [capped](../concepts/recommendation-pipeline.md#capped)

The recording rules filter cAdvisor series by `node!=""`, so your scrape config must inject a `node` label onto cAdvisor metrics:

```yaml
relabel_configs:
  - source_labels: [__meta_kubernetes_node_name]
    target_label: node
```

kube-prometheus-stack does this by default; the bundled Prometheus subchart is configured to do it as well.

### Authenticated or multi-tenant Prometheus

If the Prometheus you bring requires credentials, sits behind a private CA, or
is a Thanos / Mimir / Cortex query gateway expecting a tenant header, set the
top-level `prometheusAuth` values block — bearer token (inline or from a
rotating file), basic auth, arbitrary headers, and TLS (custom CA, mTLS, SNI
override) are all supported. The controller and the dashboard are wired
identically; the webhook needs nothing, since it never queries Prometheus. See
the [Authenticated Prometheus guide](../guides/authenticated-prometheus.md).

## TLS certificate

The admission webhook requires a TLS certificate trusted by the Kubernetes API server. Two options are supported:

- **cert-manager** (default) — install [cert-manager](https://cert-manager.io/) before the chart; with `webhook.certManager.enabled=true` (the default) the chart creates the Certificate and cert-manager injects the CA bundle.
- **Manual** — set `webhook.certManager.enabled=false`, create a `Secret` of type `kubernetes.io/tls` with `tls.crt` and `tls.key` in the release namespace, set `webhook.tlsSecretName` to its name, and set `webhook.caBundle` to the base64-encoded CA certificate that signed it. The certificate must carry the webhook Service DNS names as SANs — see the [cert-manager guide](../guides/cert-manager.md).

The webhook cannot be skipped: see [The admission webhook is required](installation.md#the-admission-webhook-is-required).
