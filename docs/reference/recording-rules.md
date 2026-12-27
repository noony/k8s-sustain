<!-- Source of truth: charts/k8s-sustain/values.yaml under `prometheusRule.groups` -->

# Recording Rules

k8s-sustain ships a set of Prometheus recording rules used to compute right-sizing recommendations and to power the dashboard. The rules are defined once in `charts/k8s-sustain/values.yaml` under `prometheusRule.groups`, which carries a YAML anchor (`&recordingRulesGroups`). Both consumers read the same list: `templates/prometheusrule.yaml` renders it into a `PrometheusRule` resource via `.Values.prometheusRule.groups`, and the bundled Prometheus subchart receives it through `prometheus.serverFiles."recording_rules.yml".groups: *recordingRulesGroups`. No sync step or drift check is needed — edit the rules in one place and both consumers update together. The list is always consumed; the `prometheusRule.enabled` toggle only gates whether the standalone `PrometheusRule` resource is rendered.

## Why recording rules?

Computing percentiles over multi-day windows from raw `container_cpu_usage_seconds_total` / `container_memory_working_set_bytes` is expensive at query time. Pre-aggregating into recording rules at write-time keeps the recommender's queries cheap and consistent.

## Rules at a glance

| Rule | Purpose |
|---|---|
| `pod_workload`, `pod_owner_kind_internal` | Pod → workload mapping (foundational); the second is a helper for the owner-name override |
| `container_cpu_usage:rate1m`, `container_memory_working_set:bytes` | Per-container usage (foundational) |
| `container_cpu_usage_by_workload:rate1m`, `container_memory_by_workload:bytes` | Per-container usage with workload labels (feeds the max-pod rules) |
| `workload_max_pod_cpu:cores`, `workload_max_pod_memory:bytes` | Busiest-replica per-pod usage — the recommender's percentile input, at an instant and over a Simulation's chart range; the memory rule is the memory surge's input too |
| `workload_max_started_pod_cpu:cores` | Busiest-replica CPU among the pods past their first 10 minutes (feeds the held rule) |
| `workload_held_pod_cpu:cores` | The CPU level the busiest started replica held for 9 of the last 11 minutes: the CPU [surge](../concepts/recommendation-pipeline.md#surge)'s input, and what the [surge watcher](../concepts/architecture.md#surge-watcher) holds against the CPU request |
| `container_*_requests_by_workload:*` | The requests an identity's pods run with (dashboard, and what the surge watcher holds a level against) |
| `container_*_limits_by_workload:*` | The limits an identity's pods run with (dashboard, and what the surge watcher holds a capped container's target against) |
| `cluster_*_savings_*`, `policy_*_savings_*` | Savings aggregates (dashboard) |
| `cluster_*_headroom_breakdown` | Used/idle/free split (dashboard) |
| `container_oom_kills` | OOM kills, each recorded once when first seen: the one definition every OOM rule derives from, and the dashboard's chart markers |
| `container_oom_kill_limit:bytes` | The memory limit each OOM kill happened at, recorded once per kill |
| `pod_container_peak_memory_24h:bytes` | 24h memory peak of each container of each live pod (foundational for the two peak anchors) |
| `container_peak_memory_24h:bytes`, `container_oom_limit_24h:bytes` | OOM floor anchors (recommender) |
| `workload_oom_24h`, `workload_drifted` | Risk signals: the OOM count feeds the recommender's OOM floor and the dashboard's At risk state; `workload_drifted` is for your own alerts and dashboards |
| `workload_*_usage:*` | Per-workload usage totals (dashboard trend) |
| `node_size`, `pod_node_size` | Node → [node size](../concepts/recommendation-pipeline.md#variants), and DaemonSet pod → the size of its node (foundational for the per-size rules) |
| `workload_max_pod_cpu_by_node_size:cores`, `workload_max_pod_memory_by_node_size:bytes` | Busiest pod of a DaemonSet among those on nodes of one size: the percentile input of that size's variant |
| `workload_max_started_pod_cpu_by_node_size:cores`, `workload_held_pod_cpu_by_node_size:cores` | The started and held rules of a DaemonSet per node size: the CPU surge input of that size's variant |
| `container_oom_kills_by_node_size`, `container_oom_kill_limit_by_node_size:bytes` | A DaemonSet's OOM kills and their killed-at limits, each under the size of the node it happened on |
| `workload_oom_by_node_size_24h`, `container_peak_memory_by_node_size_24h:bytes`, `container_oom_limit_by_node_size_24h:bytes` | The OOM floor's inputs for a DaemonSet's variants |
| `container_cpu_at_limit:cores` | The CPU limit of each container, at each minute its usage is at 95% of it or more (feeds the capped rule) |
| `container_cpu_capped_limit:cores`, `container_memory_capped_limit:bytes` | The limit a container is [capped](../concepts/recommendation-pipeline.md#capped) at, while it is: CPU at its limit in 4 of the last 5 minutes, a working set at 90% of its memory limit |
| `container_cpu_capped_limit_24h:cores`, `container_memory_capped_limit_24h:bytes` | The highest limit a container was capped at in the last 24h: the capped signals' input |
| `container_*_capped_limit_by_node_size:*`, `container_*_capped_limit_by_node_size_24h:*` | The capped-at limits of a DaemonSet's pods under the size of their node, and their 24h max: the capped signals' input for that size's variant |

## Signal contracts

Each [recommendation signal](../concepts/recommendation-pipeline.md#signals) declares what it needs from Prometheus next to its query, as a `PromContract` (`internal/recommender`): the rules it reads, the labels they aggregate by, the evaluation interval its query cost assumes, the per-size form of each rule, which it reads besides for a [DaemonSet's variants](../concepts/recommendation-pipeline.md#variants), the rules only its [history](../concepts/recommendation-pipeline.md#history) read reads, and the raw series those rules compute from, through every rule they read in turn.

| Signal | Rules it reads | Aggregated by | Interval | Per-size rules | History rules | cAdvisor series | kube-state-metrics series |
|---|---|---|---|---|---|---|---|
| CPU usage | `workload_max_pod_cpu:cores` | `namespace`, `owner_kind`, `owner_name`, `container` | 1m | `workload_max_pod_cpu_by_node_size:cores` | none | `container_cpu_usage_seconds_total` | `kube_pod_owner`, `kube_job_owner`, `kube_replicaset_owner`, `kube_pod_annotations`, `kube_pod_info`, `kube_node_status_capacity` |
| Memory usage | `workload_max_pod_memory:bytes` | the same | 1m | `workload_max_pod_memory_by_node_size:bytes` | none | `container_memory_working_set_bytes` | the same six |
| CPU surge | `workload_held_pod_cpu:cores` | the same | 1m | `workload_held_pod_cpu_by_node_size:cores` | none | `container_cpu_usage_seconds_total` | the same six |
| Memory surge | `workload_max_pod_memory:bytes` | the same | 1m | `workload_max_pod_memory_by_node_size:bytes` | none | `container_memory_working_set_bytes` | the same six |
| OOM floor | `workload_oom_24h`, `container_peak_memory_24h:bytes`, `container_oom_limit_24h:bytes` | the same | none assumed | `workload_oom_by_node_size_24h`, `container_peak_memory_by_node_size_24h:bytes`, `container_oom_limit_by_node_size_24h:bytes` | `container_oom_kills` | `container_memory_max_usage_bytes`, `container_memory_peak_working_set_bytes`, `container_memory_working_set_bytes`, `container_spec_memory_limit_bytes` | `kube_pod_container_status_restarts_total`, `kube_pod_container_status_last_terminated_reason`, `kube_pod_container_status_terminated_reason`, `kube_pod_restart_policy` and the same six |
| CPU capped | `container_cpu_capped_limit_24h:cores` | the same | none assumed | `container_cpu_capped_limit_by_node_size_24h:cores` | none | `container_cpu_usage_seconds_total` | `kube_pod_container_resource_limits`, `kube_pod_init_container_resource_limits` and the same six |
| Memory capped | `container_memory_capped_limit_24h:bytes` | the same | none assumed | `container_memory_capped_limit_by_node_size_24h:bytes` | none | `container_memory_working_set_bytes`, `container_spec_memory_limit_bytes` | the same six |

- **Labels.** A query reads a whole shard of identities at once and attributes each series by these four labels. A series missing one is dropped; a rule keeping one more, such as `pod`, would hand a container several series, and the usage signals keep only one of them.
- **Per-size rules.** Each is the per-size form of the rule beside it: the same computation over a DaemonSet's pods on nodes of one [node size](../concepts/recommendation-pipeline.md#variants), aggregated by the four labels and `node_size`, at the same interval. A signal reads them, in the same query, only for DaemonSets whose Policy sizes them per node size, and a shard of such DaemonSets counts one more set of samples per node size in the cluster against the sample budget. A history read never reads them.
- **History rules.** A rule only a signal's history read reads: the OOM floor's history counts, per step, the kills [`container_oom_kills`](#k8s_sustaincontainer_oom_kills) recorded, for the OOM markers of the Simulator and the workload detail page. The read sums it by the four labels, so it must keep them all; it keeps `pod` too.
- **Interval.** The usage signals read their rule as a plain range vector, so its 1m interval is the percentile's sample resolution and what the shard sample budget counts. The surge signals read theirs the same way, as `max_over_time(…[hold])`: a container costs one sample per minute of the hold, 1,440 at the default 24h, and nothing where `surgeHold` is `"0"`. The OOM floor reads its rules as an instant vector, one sample per rule, whatever their interval. The [capped](../concepts/recommendation-pipeline.md#capped) signals read theirs the same way, one sample per container, and nothing where the Policy sets `whenCapped: Ignore`.
- **Series.** Of the six kube-state-metrics series shared by every signal, four are what `pod_workload` maps a pod to its identity from; `kube_pod_annotations` carries the owner-name override. `kube_pod_info` and `kube_node_status_capacity` are what [`pod_node_size`](#k8s_sustainpod_node_size) maps a DaemonSet's pod to the size of its node from: without them the per-size rules record nothing, every DaemonSet keeps its one Recommendation over all nodes, and nothing else changes. The OOM floor's other four are what [`container_oom_kills`](#k8s_sustaincontainer_oom_kills) detects a kill from.
- **Per container instance.** The OOM floor reads `container_spec_memory_limit_bytes` per container instance: a restarted container runs in a new cgroup, and [`container_oom_kill_limit:bytes`](#k8s_sustaincontainer_oom_kill_limitbytes) tells the instance a kill ended from the one replacing it only while each is a series of its own. cAdvisor names an instance in its `id` label (the cgroup path) and its `name` label (the runtime's container ID); the bundled scrape drops both from every metric to save series, and keeps the last segment of `id` as `cgroup` for this one metric.

### The surge watcher's query {#surge-watcher-query}

The [surge watcher](../concepts/architecture.md#surge-watcher) reads Prometheus too, with one instant query a minute for the whole cluster. It is built from the conditions the surge and capped signals declare (`recommender.WatchQuery`), one per resource each, and each of the four declares a contract like a signal's:

| Condition | Rules it reads | Aggregated by | Interval | Rules it reads per pod | cAdvisor series | kube-state-metrics series |
|---|---|---|---|---|---|---|
| CPU level above the request | `workload_held_pod_cpu:cores`, `container_cpu_requests_by_workload:cores` | `namespace`, `owner_kind`, `owner_name`, `container` | 1m | none | `container_cpu_usage_seconds_total` | `kube_pod_owner`, `kube_job_owner`, `kube_replicaset_owner`, `kube_pod_annotations`, `kube_pod_container_resource_requests`, `kube_pod_init_container_resource_requests` |
| Memory level above the request | `workload_max_pod_memory:bytes`, `container_memory_requests_by_workload:bytes` | the same | 1m | none | `container_memory_working_set_bytes` | the same six |
| Capped at the CPU limit | `container_cpu_limits_by_workload:cores` | the same | 1m | `container_cpu_capped_limit:cores` | `container_cpu_usage_seconds_total` | `kube_pod_owner`, `kube_job_owner`, `kube_replicaset_owner`, `kube_pod_annotations`, `kube_pod_container_resource_limits`, `kube_pod_init_container_resource_limits` |
| Capped at the memory limit | `container_memory_limits_by_workload:bytes` | the same | 1m | `container_memory_capped_limit:bytes` | `container_memory_working_set_bytes`, `container_spec_memory_limit_bytes` | the same six as the CPU limit's |

```promql
label_replace(label_replace(
  (k8s_sustain:workload_held_pod_cpu:cores > 1.2 * k8s_sustain:container_cpu_requests_by_workload:cores)
  > k8s_sustain:container_cpu_requests_by_workload:cores + 0.01,
  "resource", "cpu", "", ""), "condition", "surge", "", "")
or
label_replace(label_replace(
  (k8s_sustain:workload_max_pod_memory:bytes > 1.2 * k8s_sustain:container_memory_requests_by_workload:bytes)
  > k8s_sustain:container_memory_requests_by_workload:bytes + 15728640,
  "resource", "memory", "", ""), "condition", "surge", "", "")
or
label_replace(label_replace(
  max by (namespace, owner_kind, owner_name, container) (k8s_sustain:container_cpu_capped_limit:cores)
  > k8s_sustain:container_cpu_limits_by_workload:cores / 1.2,
  "resource", "cpu", "", ""), "condition", "capped", "", "")
or
label_replace(label_replace(
  max by (namespace, owner_kind, owner_name, container) (k8s_sustain:container_memory_capped_limit:bytes)
  > k8s_sustain:container_memory_limits_by_workload:bytes / 1.2,
  "resource", "memory", "", ""), "condition", "capped", "", "")
```

Each of the first two sides keeps the containers whose level is above the request their pods run with by more than 20% and by more than 10m CPU or 15Mi memory, valued at the level. Both rules of a side aggregate by the same four labels, so they match one to one, and a container whose pods run without a request of the resource has no series to match.

Each of the last two keeps the containers [capped](../concepts/recommendation-pipeline.md#capped) now at a limit that 1.2 times would lift above the limit their pods run with, valued at the limit they are capped at. The capped rule is per pod, so the query takes its max by the four labels itself: the highest limit among the identity's capped pods. A container whose pods already declare the raised limit is not returned: on CPU the rule still reads it as capped at the old limit for a minute, and on memory until the kubelet applies the new one.

The two `label_replace` name the resource and the condition on every series: `or` matches on every label but the metric name, so without them a container above its request on both resources would lose its memory series to its CPU one, and a container capped at both limits one of its two series, which have no metric name. The watcher asks every minute because that is how often the rules are evaluated.

The same test holds the chart to these contracts as to the signals', and fails when no promtool fixture evaluates this exact query with expected samples (`surge_watch_test.yaml`).

`go test ./hack/signalcontract`, part of `make test`, checks the chart against every contract. Each rule a signal reads must be recorded in `prometheusRule.groups`, be one aggregation `by` exactly the declared labels over its whole expression (a per-size rule by those and `node_size`), and evaluate at the declared interval. It and every rule it reads in turn, such as `container_oom_kills` or `pod_workload`, must be evaluated with expected samples by a promtool fixture in `charts/k8s-sustain/tests/promtool/` (run by `make helm-promtool`). Following the rules they read down to raw series, those series must be exactly the declared ones, and each must be kept by its exporter's keep-list in the bundled Prometheus: the `metric_relabel_configs` of `prometheus.scrapeConfigs.kubernetes-nodes-cadvisor`, or of the `kube-state-metrics` job in `prometheus.extraScrapeConfigs`. A series read per container instance must come out of the cAdvisor job's `metric_relabel_configs` as two series for two instances of one container: the test applies them to two such samples, and fails on an action it cannot apply. A signal that needs a series the chart does not keep yet, such as cAdvisor's CFS throttling counters, fails the test until the keep-list keeps it. Expressions are read textually, without the PromQL parser, so a rule a signal reads has to stay a single `<aggregation> by (…) (…)`. A history rule is held to less: it must be recorded, and a promtool fixture must evaluate it alone with expected samples that each carry the four labels, which `make helm-promtool` holds to the rule's real output. A rule a watched condition reads per pod is held to the same. The same test holds the controller's own node-size function to [`node_size`](#k8s_sustainnode_size): for every node of the rule's promtool fixture it must give the size the fixture expects of the rule, so the two name a node alike.

If you bring your own Prometheus, it must scrape every series in the table, and keep a label telling a container's instances apart on `container_spec_memory_limit_bytes`, such as cAdvisor's `id`, which kube-prometheus-stack keeps.

## Rules

### `k8s_sustain:pod_workload`

```promql
(
  max by (namespace, pod, owner_kind, owner_name) (
    kube_pod_owner{
      owner_kind=~"StatefulSet|DaemonSet|Job",
      owner_is_controller="true"
    }
    unless on(namespace, pod) (
      label_replace(kube_pod_owner{owner_kind="Job", owner_is_controller="true"},
                    "job_name", "$1", "owner_name", "(.*)")
      * on(namespace, job_name) group_left
      max by (namespace, job_name) (
        kube_job_owner{owner_kind="CronJob", owner_is_controller="true"}
      )
    )
  )
)
unless on(namespace, pod) kube_pod_annotations{annotation_k8s_sustain_io_owner_name=~"[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?"}
```

Five rules share this name and map each pod to the identity the controller groups it under (`workload.ResolveControllerOwner`, then `workload.ApplyOwnerNameOverride`):

1. Direct owners (StatefulSet, DaemonSet, Job), excluding CronJob-owned Jobs — shown above.
2. Pod → Job → CronJob via `kube_job_owner`.
3. Pod → ReplicaSet → Deployment.
4. Pod → ReplicaSet → Argo Rollout.
5. Owner-name override: pods whose `kube_pod_annotations` carry an `annotation_k8s_sustain_io_owner_name` (the pod's own [`k8s.sustain.io/owner-name`](annotation.md#annotations-and-labels) annotation) that is a valid, non-empty Kubernetes label value. `owner_name` becomes the annotation value; `owner_kind` is the kind of the pod's controller as the controller resolves it (the Deployment or Rollout of its ReplicaSet, the CronJob of its Job, otherwise the controller's own kind, whatever it is), or `Pod` when the pod has no controller.

Rules 1–4 end with `unless on(namespace, pod) kube_pod_annotations{annotation_k8s_sustain_io_owner_name=~"…"}`, so a pod with an override is mapped only by rule 5 and every pod has at most one row. The CronJob exclusion in rule 1 likewise stops a pod carrying both `owner_kind=Job` and `owner_kind=CronJob`.

Rules 1–4 map only the kinds a Policy can manage. A pod whose controller is of another kind (an orphan ReplicaSet, a ReplicationController, a custom controller) has no row without an override: the controller resolves it to an identity of that kind, which no Policy manages and nothing queries. With an override, rule 5 maps it under that kind, as the controller groups it, never under `Pod`, so its usage stays out of a bare-pod identity of the same name.

`go test ./hack/kindcontract`, part of `make test`, fails when rules 1–4 stop covering exactly the kinds a Policy can manage the way the controller resolves them: rule 1's `owner_kind` regex must name exactly the kinds whose pods the controller resolves straight to their controller, and the `kube_replicaset_owner` and `kube_job_owner` selectors exactly the kinds `workload.ResolveControllerOwner` resolves a ReplicaSet or a Job to. A kind left out gets no usage, so no Recommendation, ever.

All five rules select the annotation with the same regex, `[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?`. PromQL anchors a regex matcher at both ends, so it matches exactly the non-empty values Kubernetes accepts as a label value (apimachinery's `IsValidLabelValue`: at most 63 characters, alphanumerics, `-`, `_` and `.`, starting and ending with an alphanumeric), which are the values the controller applies the override for (`workload.ApplyOwnerNameOverride`). A pod whose annotation is empty or invalid keeps its real owner in rules 1–4, as it does in the controller, and a bare pod with one is not mapped at all. `go test ./hack/signalcontract` fails when their regexes differ or stop matching exactly the values the controller accepts, when rule 5 gives a pod without a controller another kind than the controller does, or when the bundled kube-state-metrics stops exporting the annotation. `pod_workload_owner_name_test.yaml` pins the kind rule 5 gives a pod of each controller kind.

Rule 5 needs the kube-state-metrics `metricAnnotationsAllowList: ["pods=[k8s.sustain.io/owner-name]"]` setting (the `--metric-annotations-allowlist` flag, on by default in the bundled subchart); without it, pods using the override are mapped to their real owner, and bare pods not at all.

### `k8s_sustain:pod_owner_kind_internal`

Helper for rule 5: the kind of each pod's controller as `workload.ResolveControllerOwner` resolves it (the CronJob of a CronJob's Job, the Deployment or Rollout of a ReplicaSet, otherwise the controller's own kind), with no owner-name exclusion, so it has a row for every pod with a controller, overridden or not. Its last alternative selects every controller kind: filtering it would make rule 5 map the pods of a kind it leaves out as `Pod`. `go test ./hack/kindcontract` holds its ReplicaSet and Job selectors to the kinds the controller resolves them to, and fails when that last alternative gains an `owner_kind` matcher. Not meant to be queried directly.

### `k8s_sustain:container_cpu_usage:rate1m`

```promql
max by (namespace, pod, container) (
  (
    (
      container_cpu_usage_seconds_total{container!="", container!="POD", image!="", node!=""}
      - container_cpu_usage_seconds_total{container!="", container!="POD", image!="", node!=""} offset 1m
    )
    /
    (
      timestamp(container_cpu_usage_seconds_total{container!="", container!="POD", image!="", node!=""})
      - timestamp(container_cpu_usage_seconds_total{container!="", container!="POD", image!="", node!=""} offset 1m)
    )
    >= 0
    unless
    resets(container_cpu_usage_seconds_total{container!="", container!="POD", image!="", node!=""}[2m]) > 0
  )
  or
  rate(container_cpu_usage_seconds_total{container!="", container!="POD", image!="", node!=""}[1m])
  or
  (
    rate(container_cpu_usage_seconds_total{container!="", container!="POD", image!="", node!=""}[5m])
    and
    count_over_time(container_cpu_usage_seconds_total{container!="", container!="POD", image!="", node!=""}[1m])
  )
)
```

Per-container CPU usage rate over one minute, no workload labels. A
one-minute rate preserves the sub-5m bursts a longer window would smooth
away (matters for percentile-based rightsizing). `max by (namespace, pod,
container)` deduplicates cAdvisor's occasional double-emission (cgroup v1+v2
hierarchies, scrape transitions) so downstream `*` joins don't break with
many-to-many. `node!=""` drops cAdvisor series that briefly lose the node
label during scrape transitions.

The first operand is the counter's increase between two samples, the last
one at this evaluation and the last one at the previous evaluation a minute
earlier, divided by the time between those two samples' own timestamps.
cAdvisor stamps its samples itself: at the bundled 20s scrape interval they
land 10s to 45s apart, never on the rule's evaluation clock, and the time an
increase really spans is the only divisor that gives its rate:

- `rate()` over a subquery such as `[1m:10s]` re-stamps the samples on the
  subquery's step. A constant load then reads anywhere from a third to one
  and a half times its rate, which inflates every high percentile taken
  over the rule.
- `rate()` over a range selector such as `[1m]` extrapolates at most half a
  sample gap beyond its window's first and last sample. It never reads a
  constant load high, but reads it low whenever the window's edge falls in
  a long gap between two samples, about a tenth low on average. It is the
  second operand, for the evaluations the first has no value for.

Consecutive evaluations share a sample: the one an evaluation measures from
is the one the previous evaluation measured up to. Every increase of the
counter is counted exactly once, so a sum or an average over the rule is the
container's usage, as a high percentile over it is the container's rate.
This holds on two conditions:

- The `offset` equals the group's `interval`.
- Every sample stamped before the instant an evaluation reads is in
  Prometheus when it runs. A cAdvisor sample is not: it carries the time
  cAdvisor collected it, and reaches Prometheus when the next scrape ends,
  up to 20s later at the bundled scrape. An evaluation that runs in between
  takes the sample before it as the last one. The next evaluation measures
  from the late sample, and the increase between the two is in no recorded
  value. How often that happens depends on where the group's evaluations
  fall between a node's scrapes, which is fixed for an installation: from
  never to almost every evaluation, which leaves out over a quarter of that
  node's usage, and any burst inside it.

The group therefore sets `query_offset: 30s`: each evaluation reads the
series as they were 30s earlier, when every sample up to that instant has
arrived, and stamps what it records with that instant. Both CPU rules are
recorded 30s late; the rules of other groups read their latest sample as
before.

`query_offset` on a rule group needs Prometheus 2.53 or later, and in a
`PrometheusRule` prometheus-operator 0.78 or later: the CRD of an older
operator has no such field, and the group is evaluated without delay. If
your samples reach Prometheus more than 30s after their own timestamp (a
cAdvisor scrape that takes longer, a remote-write hop in front of the
ruler), raise the offset to cover it.

A value is recorded only at an evaluation with a sample newer than the
previous one. The first operand that has a value gives it:

| The container | Recorded |
|---|---|
| has a new sample and one a minute earlier | The rate between the two (first operand). An idle container reads `0`. |
| has no new sample (it ended, or a scrape was missed) | Nothing: both samples are the same one, the division is `0/0`, and `>= 0` drops the `NaN`. After a missed scrape, the next evaluation's rate covers the whole gap. A container that ended has no series from the minute after its last sample. |
| restarted in between | `rate()` over the last minute (second operand), which counts restarts. A restart zeroes the counter, so the difference is not a rate: `>= 0` drops it when it is negative, and `unless resets(…[2m]) > 0` when the new instance's counter has already passed the old one's. The 2m reach back to the sample the `offset` reads, so the second operand decides for two minutes after a restart. |
| has no sample a minute earlier: its first minute, or its whole life when it is gone within a minute, as a short Job's pod is | `rate()` over the last minute (second operand). It is never above the counter's rate between the samples it holds, and reads lower the less of the minute those samples cover: a container seen through two samples 15s to 30s apart reads a third to two thirds of its rate. |
| has a single sample in the last minute and no difference to take | The 5m rate (third operand), which averages over 5m. At the bundled scrape this is rare. |

The 5m rate is recorded only for a container with a sample in the last
minute (`and count_over_time(…[1m])`). Without that, it would go on recording
a decaying rate for four minutes after a container's last sample, usage the
first operand has already counted.

The three operands are chosen series by series, inside the one `max by`.
Where a scrape keeps a label that tells a container's instances apart on the
CPU counter (cAdvisor's `id` or `name`, which the bundled scrape drops), a
restarted container has one series per instance: the new instance's first
minute is read by `rate()` over the last minute on its own series, and the
minute of the restart records the higher of that and the ended instance's
last rate.

**A scrape that writes staleness markers.** The bundled scrape keeps
cAdvisor's own timestamps, so a container's series stays readable for five
minutes after its last sample and its final stretch is read by the first
operand, as the difference from the sample before. A scrape with
`honor_timestamps: false` or `track_timestamps_staleness: true` instead ends
the series one scrape after the container's last sample. The evaluation
after it finds no current sample, so the first operand has no value, and
the samples since the previous evaluation are read by the other two:

| The final stretch holds | Recorded |
|---|---|
| two samples or more | `rate()` over the last minute: the usage of the stretch, averaged over the minute. |
| a single sample | The 5m rate, the container's average over its last five minutes, for a minute in which it ran only part of the time: a container at 0.5 cores whose last sample falls 20s into the stretch records about 0.43 where the minute's average is 0.17. |
| no sample | Nothing. |

At a container's two ends the sum over the rule runs slightly high. Its
first value extrapolates to the evaluation, past the sample the next value
measures from, and its last value is the rate over a final stretch shorter
than the minute it is recorded for, or with staleness markers the 5m rate
for such a stretch. Over a container's whole life that adds about 20 seconds
of its usage on average, a minute at most.

If you bring your own Prometheus, scrape cAdvisor at an interval under one
minute, so that every evaluation has a new sample. At a longer interval the
evaluations between two samples record nothing, and each recorded rate is
the average since the previous sample, which smooths bursts shorter than
the scrape interval.

### `k8s_sustain:container_cpu_usage_by_workload:rate1m`

```promql
k8s_sustain:container_cpu_usage:rate1m
* on(namespace, pod) group_left(owner_kind, owner_name)
k8s_sustain:pod_workload
```

Per-container CPU rate enriched with workload labels. Retains the `pod` label, so it is the input to `workload_max_pod_cpu:cores` (busiest-replica collapse) and to the dashboard's per-pod queries.

### `k8s_sustain:container_memory_working_set:bytes`

```promql
max by (namespace, pod, container) (
  container_memory_working_set_bytes{
    container!="",
    container!="POD",
    image!="",
    node!=""
  }
)
```

Per-container memory working set (excludes reclaimable page cache).
The outer `max by (namespace, pod, container)` deduplicates series that
cAdvisor can briefly emit twice for the same container (cgroup v1+v2
hierarchies, scrape transitions); without it, downstream `or` and `*`
joins would inflate values or fail with many-to-many. `node!=""` drops
cAdvisor series that briefly lose the node label.

### `k8s_sustain:container_memory_by_workload:bytes`

```promql
k8s_sustain:container_memory_working_set:bytes
* on(namespace, pod) group_left(owner_kind, owner_name)
k8s_sustain:pod_workload
```

Per-container memory with workload labels. Retains the `pod` label, so it is the input to `workload_max_pod_memory:bytes` (busiest-replica collapse) and to the dashboard's per-pod queries.

### `k8s_sustain:container_cpu_requests_by_workload:cores`

```promql
max by (namespace, container, owner_kind, owner_name) (
  (
    kube_pod_container_resource_requests{resource="cpu", container!="", container!="POD"}
    or
    kube_pod_init_container_resource_requests{resource="cpu", container!="", container!="POD"}
  )
  * on(namespace, pod) group_left(owner_kind, owner_name)
  k8s_sustain:pod_workload
)
```

Per-container CPU requests with workload labels: the highest request among the identity's pods. Used for current-vs-recommended comparison, and by the [surge watcher](../concepts/architecture.md#surge-watcher), which starts a Policy's pass when a container's held CPU level is above it ([its query](#surge-watcher-query)). Unions regular and init containers — kube-state-metrics reports init/sidecar requests under the separate `kube_pod_init_container_resource_requests` metric, so the `or` is required for the request line to appear for sidecars on the dashboard. Container names are unique across both lists, so one series is produced per container.

### `k8s_sustain:container_memory_requests_by_workload:bytes`

```promql
max by (namespace, container, owner_kind, owner_name) (
  (
    kube_pod_container_resource_requests{resource="memory", container!="", container!="POD"}
    or
    kube_pod_init_container_resource_requests{resource="memory", container!="", container!="POD"}
  )
  * on(namespace, pod) group_left(owner_kind, owner_name)
  k8s_sustain:pod_workload
)
```

Per-container memory requests with workload labels: the highest request among the identity's pods. The surge watcher holds the busiest replica's working set against it.

### `k8s_sustain:container_cpu_limits_by_workload:cores`

```promql
max by (namespace, container, owner_kind, owner_name) (
  (
    kube_pod_container_resource_limits{resource="cpu", container!="", container!="POD"}
    or
    kube_pod_init_container_resource_limits{resource="cpu", container!="", container!="POD"}
  )
  * on(namespace, pod) group_left(owner_kind, owner_name)
  k8s_sustain:pod_workload
)
```

Per-container CPU limits with workload labels. Reflects the per-pod cgroup limit (the value the webhook injects on admission), which can differ from the static `Deployment.spec.template` value the operator deliberately never touches. Unions regular and init containers (see the CPU requests rule above). The surge watcher holds 1.2 times the limit a container is capped at against it: the highest limit among the identity's pods.

### `k8s_sustain:container_memory_limits_by_workload:bytes`

```promql
max by (namespace, container, owner_kind, owner_name) (
  (
    kube_pod_container_resource_limits{resource="memory", container!="", container!="POD"}
    or
    kube_pod_init_container_resource_limits{resource="memory", container!="", container!="POD"}
  )
  * on(namespace, pod) group_left(owner_kind, owner_name)
  k8s_sustain:pod_workload
)
```

Per-container memory limits with workload labels. Same rationale as the CPU limits rule, and the surge watcher reads it the same way.

### `k8s_sustain:cluster_cpu_savings_cores`

```promql
sum(
  k8s_sustain_workload_template_cpu_cores
  - on(namespace, owner_kind, owner_name, container, policy)
  k8s_sustain_recommended_cpu_cores{node_size=""}
)
```

Cluster-total CPU savings: sum of `template_request - recommendation`. Uses `k8s_sustain_workload_template_cpu_cores` (the original pod-template request, stable across webhook injection) so savings reflect the gap from the user's original spec, not the injected pod's already-rightsized value.

The rule reads the Recommendation over all nodes alone (`node_size=""`): a DaemonSet's recommended gauge has one more series per node size it holds a variant for, which the rule leaves out, so a DaemonSet counts once, with the value its pods get on a node whose size has no variant.

Both gauges exist only for the live members of the identities a Policy governs, under that Policy, so the savings rules count each member once: a member that is deleted, opts out or becomes part of a Conflicted identity drops out at its Policy's next reconcile, and one that moves to another Policy counts under the new one only, once both have reconciled (see [Series lifecycle](metrics.md#series-lifecycle)).

### `k8s_sustain:cluster_memory_savings_bytes`

```promql
sum(
  k8s_sustain_workload_template_memory_bytes
  - on(namespace, owner_kind, owner_name, container, policy)
  k8s_sustain_recommended_memory_bytes{node_size=""}
)
```

Cluster-total memory savings, same delta as the CPU rule.

### `k8s_sustain:cluster_cpu_savings_ratio`

```promql
k8s_sustain:cluster_cpu_savings_cores
/ on()
sum(k8s_sustain_workload_template_cpu_cores)
```

Ratio of saved CPU cores to total templated CPU cores.

### `k8s_sustain:cluster_memory_savings_ratio`

```promql
k8s_sustain:cluster_memory_savings_bytes
/ on()
sum(k8s_sustain_workload_template_memory_bytes)
```

Ratio of saved memory to total templated memory.

### `k8s_sustain:policy_cpu_savings_cores`

```promql
sum by (policy) (
  k8s_sustain_workload_template_cpu_cores
  - on(namespace, owner_kind, owner_name, container, policy)
  k8s_sustain_recommended_cpu_cores{node_size=""}
)
```

Per-policy CPU savings: the members of the identities the policy governs. Carries a static `resource="cpu"` label.

### `k8s_sustain:policy_memory_savings_bytes`

```promql
sum by (policy) (
  k8s_sustain_workload_template_memory_bytes
  - on(namespace, owner_kind, owner_name, container, policy)
  k8s_sustain_recommended_memory_bytes{node_size=""}
)
```

Per-policy memory savings. Carries a static `resource="memory"` label.

### `k8s_sustain:cluster_cpu_headroom_breakdown`

```promql
label_replace(sum(k8s_sustain:container_cpu_usage:rate1m), "segment", "used", "", "")
or
label_replace(
  sum(kube_pod_container_resource_requests{resource="cpu", container!="", container!="POD"}) - sum(k8s_sustain:container_cpu_usage:rate1m),
  "segment", "idle", "", ""
)
or
label_replace(
  sum(kube_node_status_allocatable{resource="cpu"}) - sum(kube_pod_container_resource_requests{resource="cpu", container!="", container!="POD"}),
  "segment", "free", "", ""
)
```

Splits cluster CPU into `segment` values: `used` (actual usage), `idle` (requested but unused), `free` (allocatable but not requested). Inputs are raw kube-state-metrics / cAdvisor (not the `*_by_workload` rules) so static pods, mirror pods, and bare pods without an owner mapping still count toward usage and idle — otherwise `free` would be overstated by their un-subtracted requests.

### `k8s_sustain:cluster_memory_headroom_breakdown`

```promql
label_replace(sum(k8s_sustain:container_memory_working_set:bytes), "segment", "used", "", "")
or
label_replace(
  sum(kube_pod_container_resource_requests{resource="memory", container!="", container!="POD"}) - sum(k8s_sustain:container_memory_working_set:bytes),
  "segment", "idle", "", ""
)
or
label_replace(
  sum(kube_node_status_allocatable{resource="memory"}) - sum(kube_pod_container_resource_requests{resource="memory", container!="", container!="POD"}),
  "segment", "free", "", ""
)
```

Same `used`/`idle`/`free` split, for memory. Same rationale as CPU: raw inputs so unmapped pods are counted.

### `k8s_sustain:container_oom_kills`

```promql
(
  (
    (
      max by (namespace, pod, container) (
        kube_pod_container_status_restarts_total{container!="", container!="POD"}
      )
      - on(namespace, pod, container)
      max by (namespace, pod, container) (
        last_over_time(kube_pod_container_status_restarts_total{container!="", container!="POD"}[10m] offset 1m)
      )
      > 0
    )
    and on(namespace, pod, container)
    max by (namespace, pod, container) (
      kube_pod_container_status_last_terminated_reason{reason="OOMKilled", container!="", container!="POD"}
    )
  )
  or
  (
    (
      max by (namespace, pod, container) (
        kube_pod_container_status_terminated_reason{reason="OOMKilled", container!="", container!="POD"}
      )
      unless on(namespace, pod, container)
      max by (namespace, pod, container) (
        max_over_time(kube_pod_container_status_terminated_reason{reason="OOMKilled", container!="", container!="POD"}[24h] offset 1m)
      )
    )
    and on(namespace, pod)
    max by (namespace, pod) (kube_pod_restart_policy{type="Never"})
  )
)
* on(namespace, pod) group_left(owner_kind, owner_name)
k8s_sustain:pod_workload
```

OOM kills per (namespace, pod, container), labelled with the identity's `owner_kind` and `owner_name`, each recorded once, at the evaluation that first sees it. A sample's value is the number of kills first seen at that evaluation; between kills the series has no sample at all, so a container never killed costs nothing. This is the one definition of an OOM kill: [`workload_oom_24h`](#k8s_sustainworkload_oom_24h) counts its samples, [`container_oom_kill_limit:bytes`](#k8s_sustaincontainer_oom_kill_limitbytes) records the memory limit each happened at, the dashboard's chart markers read it, and the [Pod OOM watcher](../concepts/architecture.md#pod-oom-watcher) applies the same definition to the pods it sees. A kill is one of:

- **A restart whose last termination is `OOMKilled`.** The kubelet restarts the container in place: a Deployment's, StatefulSet's, DaemonSet's or Rollout's, or a Job's with `restartPolicy: OnFailure`. The restart count is compared with the previous evaluation, one group interval (1m) earlier, so consecutive evaluations count each restart once; `last_over_time` skips the staleness markers a failed scrape writes, so a kube-state-metrics gap of up to 10 minutes delays its restarts instead of losing them. `last_terminated_reason` only gates the restart: kube-state-metrics keeps it at 1 for as long as that kill is the container's last termination, the rest of the pod's life if it never fails again. Under `Always` or `OnFailure` only the restart counts a kill, even when a scrape catches the container's brief terminated state before it.
- **A container that will not restart turning `OOMKilled`.** In a pod whose `restartPolicy` is `Never`, such as a Job's, a CronJob's or a bare pod, the kill stays the container's current termination until the pod is deleted and never becomes a last termination. It counts the first time it is seen, and not while it was already seen in the previous 24h, so a scrape gap does not count it twice.

The rule follows `pod_workload` in the `k8s_sustain.workload_mapping` group: rules of one group run in order at the same instant, so a pod killed before kube-state-metrics first scraped it is already mapped by `pod_workload` when this rule first sees the kill. Each kill carries its identity, so it keeps counting after its pod is deleted. `charts/k8s-sustain/tests/promtool/container_oom_kills_test.yaml` pins each case.

**Caveats:**

- A restart before the container's first scrape, or inside a kube-state-metrics gap longer than 10 minutes, is not counted, and neither is a kill whose pod is created and deleted between two scrapes.
- Two restarts between consecutive evaluations both count when the later one's termination is `OOMKilled`, and neither counts otherwise.
- When `kube_pod_container_status_terminated_reason` first reaches Prometheus, a `Never` pod whose status still holds an old OOM kill counts it once, as though it had just happened. A `Never` pod recreated under the same name within 24h of a kill is not counted again.

### `k8s_sustain:pod_container_peak_memory_24h:bytes`

```promql
max by (namespace, pod, owner_kind, owner_name, container) (
  (
    label_replace(
      max by (namespace, pod, container) (max_over_time(container_memory_max_usage_bytes{container!="", container!="POD", image!="", node!=""}[24h])),
      "_src", "max_usage", "", ""
    )
    or
    label_replace(
      max by (namespace, pod, container) (max_over_time(container_memory_peak_working_set_bytes{container!="", container!="POD", image!="", node!=""}[24h])),
      "_src", "peak_ws", "", ""
    )
    or
    label_replace(
      max by (namespace, pod, container) (max_over_time(container_memory_working_set_bytes{container!="", container!="POD", image!="", node!=""}[24h:1m])),
      "_src", "working_set", "", ""
    )
  )
  * on(namespace, pod) group_left(owner_kind, owner_name)
  k8s_sustain:pod_workload
)
```

True 24h memory peak of each container of each live pod: the kernel high-water mark (cgroup v1 `max_usage_bytes`, cgroup v2 `peak_working_set_bytes`) or the working-set max, whichever is higher. It catches sub-scrape spikes that working set alone misses. The cgroup limit is deliberately excluded — see [`container_oom_limit_24h:bytes`](#k8s_sustaincontainer_oom_limit_24hbytes).

This is the only rule that scans the 24h of cAdvisor memory samples. The two peak rules the OOM floor reads, per workload and per node size, are aggregations of it, read at the evaluation that recorded it: they come after it in the same group. A pod that is gone has no series here, though its samples are still in the 24h window: the join to `pod_workload` keeps live pods only.

### `k8s_sustain:container_peak_memory_24h:bytes`

```promql
max by (namespace, owner_kind, owner_name, container) (
  k8s_sustain:pod_container_peak_memory_24h:bytes
)
```

True 24h memory peak per (workload, container): the highest [pod peak](#k8s_sustainpod_container_peak_memory_24hbytes) among the workload's live pods. The recommender uses it as the peak anchor of the OOM floor.

### `k8s_sustain:container_oom_kill_limit:bytes`

```promql
max by (namespace, pod, container) (
  last_over_time(container_spec_memory_limit_bytes{container!="", container!="POD", image!="", node!=""}[15m])
  unless
  last_over_time(container_spec_memory_limit_bytes{container!="", container!="POD", image!="", node!=""}[3m])
)
* on(namespace, pod, container) group_left(owner_kind, owner_name)
(k8s_sustain:container_oom_kills offset 3m > bool 0)
```

The memory limit each OOM kill happened at, per (namespace, pod, container), labelled with the identity's `owner_kind` and `owner_name`: one sample per kill [`container_oom_kills`](#k8s_sustaincontainer_oom_kills) records, three minutes after it, and none otherwise.

A restarted container runs in a new cgroup, which cAdvisor reports as a series of its own as long as the scrape keeps a label telling the instances apart (see [Signal contracts](#signal-contracts)). The kill ends one instance, and that instance's last sample is the limit the kernel killed it at: a raise that reached the container in place before the kill is in it, and k8s-sustain's response to the kill is not. The [Pod OOM watcher](../concepts/architecture.md#pod-oom-watcher) triggers a reconcile within seconds of a kill, and the raise lands on the next instance, which the rule leaves out. Reading the container's merged series instead, the anchor would be the raised limit, held for 24h as though the kernel had killed at it, or the limit from before a raise that came shortly before the kill.

The kill is read 3 minutes after it was recorded, and the instances it ended are those with no sample in those 3 minutes: the kubelet restarts a container, and kube-state-metrics reports the restart, only once the old cgroup is gone, while the next instance is scraped in the meantime. The window starts exactly at the kill because the rule shares the kill rule's group, `k8s_sustain.workload_mapping`, whose evaluations are one interval apart. The 15-minute window reaches back past a crash-loop back-off of up to 5 minutes between the kill and the restart that reveals it.

**Caveats:**

- Instances of a fast crash loop ending within the window give the highest of their limits, which is the last one unless the limit was lowered in between.
- An instance killed before cAdvisor first scraped it has no sample: its kill is anchored by an earlier instance ending in the window, or not at all.
- The next instance counts too when it ends before cAdvisor scrapes it after the kill was recorded: unless it was OOM-killed itself, a raise k8s-sustain applied to it inflates the anchor.
- Without a label telling instances apart, the killed instance and the next one are one series that has not ended, and only a kill whose container never restarts, such as a `restartPolicy: Never` pod's, is anchored.

`charts/k8s-sustain/tests/promtool/oom_limit_anchor_test.yaml` pins a raise after the kill, before or after the new instance's first sample, a second kill shortly after an in-place raise, a next instance killed within a minute, a genuine kill at the raised limit, an in-place downsize before the kill, a crash-loop back-off and a `Never` pod.

### `k8s_sustain:container_oom_limit_24h:bytes`

```promql
max by (namespace, owner_kind, owner_name, container) (
  max_over_time(k8s_sustain:container_oom_kill_limit:bytes[24h])
)
```

The highest limit a container's OOM kills happened at in the last 24h, per (workload, container), as [`container_oom_kill_limit:bytes`](#k8s_sustaincontainer_oom_kill_limitbytes) recorded them. The recommender uses it as a bump anchor — when a container OOM'd recently, its memory recommendation floor is `max(peak_working_set_24h, killed_at_limit × 1.20)` — to push the request above the limit the kernel killed at.

A limit is recorded only at a kill, never while the workload sits at the raised limit afterward. This is what prevents the feedback loop the `container_peak_memory_24h:bytes` rule avoids: once the workload fits after a bump, no new kill records the raised limit, so the anchor stays at the limit the container was killed at and drains 24h after the last kill, when the recommender falls back to the percentile. A kill carries its identity, so a deleted pod's kill stays in the anchor.

### `k8s_sustain:workload_oom_24h`

```promql
sum by (namespace, owner_kind, owner_name, container) (
  sum_over_time(k8s_sustain:container_oom_kills[24h])
)
```

OOM kills in the last 24h, per (workload, container): the kills [`container_oom_kills`](#k8s_sustaincontainer_oom_kills) recorded in the window. A kill stops counting 24h after it was recorded, whatever its container does since: a container OOM-killed once, then running clean or restarted again for another reason, counts that kill for 24h and then not at all. The `container` label is kept through the outer sum so the OOM recency signal is per-container: the recommender floors the memory of only the containers that actually OOMed — an innocent sidecar in the same pod keeps its pure percentile recommendation. Workload-level consumers (dashboard risk badge, attention queue, detail-page count, and the young-workload age-gate bypass) re-aggregate at query time with `sum by (namespace, owner_kind, owner_name)`. `charts/k8s-sustain/tests/promtool/workload_oom_24h_test.yaml` pins the count.

### `k8s_sustain:workload_drifted`

```promql
max by (namespace, owner_kind, owner_name) (k8s_sustain_workload_stale_pods > bool 0)
```

Boolean (0/1) per workload identity: 1 when at least one live pod of the identity's members is not yet running the recommendation's requests (`k8s_sustain_workload_stale_pods > 0`); limits alone never count, nor does a request increase below the policy's upsize threshold. The k8s-sustain dashboard reads `k8s_sustain_workload_stale_pods` directly; this rule is for alerts and external dashboards.

### `k8s_sustain:workload_cpu_usage:cores`

```promql
sum by (namespace, owner_kind, owner_name, container) (
  k8s_sustain:container_cpu_usage_by_workload:rate1m
)
```

Total CPU usage summed across all replicas, per container, per workload. Used by the dashboard trend view, **not** by the recommender (which uses `workload_max_pod_cpu:cores`).

### `k8s_sustain:workload_memory_usage:bytes`

```promql
sum by (namespace, owner_kind, owner_name, container) (
  k8s_sustain:container_memory_by_workload:bytes
)
```

Total memory working set summed across all replicas, per container, per workload. Dashboard trend view only.

### `k8s_sustain:workload_max_pod_cpu:cores`

```promql
max by (namespace, owner_kind, owner_name, container) (
  k8s_sustain:container_cpu_usage_by_workload:rate1m
)
```

Busiest-replica CPU rate, per container, per workload: at each instant this is the hottest live pod. The recommender runs `quantile_over_time(p, …)` over this to get a true per-pod percentile that covers the busiest replica — so it needs no replica division and no separate per-pod floor.

Collapsing across pods **here** (in the recording rule) rather than at query time is deliberate: it keeps the recommender's `quantile_over_time(p, …[window])` range-vector scan cheap (one series per workload×container instead of one per historical pod) and immune to pod-name churn — a pod that briefly ran hot then died is the `max` for only those instants and drops out afterward, so its partial-lifetime samples can't distort the percentile.

This rule (and `workload_max_pod_memory:bytes` below) lives in the `k8s_sustain.workload_max_pod` group, which evaluates at `interval: 1m`. The recommender reads it as a plain range vector rather than a `[window:1m]` subquery, so that `interval` **is** the percentile's effective sample resolution — there is no subquery step left to resample it. Raising the group's interval to cut Prometheus load would coarsen every recommendation percentile in the product; it is not a free knob, and the usage signals' [contract](#signal-contracts) fails the build when it changes.

### `k8s_sustain:workload_max_pod_memory:bytes`

```promql
max by (namespace, owner_kind, owner_name, container) (
  k8s_sustain:container_memory_by_workload:bytes
)
```

Busiest-replica memory working set, per container, per workload. Same rationale and percentile usage as `workload_max_pod_cpu:cores` above. The memory [surge](../concepts/recommendation-pipeline.md#surge) reads its max over the hold: a working set is a level already, the one a container reaches at its start included.

### `k8s_sustain:workload_max_started_pod_cpu:cores`

```promql
max by (namespace, owner_kind, owner_name, container) (
  k8s_sustain:container_cpu_usage_by_workload:rate1m
  and on(namespace, pod, container)
  last_over_time(k8s_sustain:container_cpu_usage_by_workload:rate1m[5m] offset 10m)
)
```

[`workload_max_pod_cpu:cores`](#k8s_sustainworkload_max_pod_cpucores) over the pods past their start only: those whose container already had a CPU rate recorded 10 minutes earlier. A pod's first minutes are start-up work, not load. Counted, a rollout would read as a rise that stays, and a workload deployed every day would stay sized for its start.

- A pod counts from 10 minutes after its first recorded rate, about 11 minutes after its container starts.
- The age comes from the rate rule itself, so no pod start time has to be scraped.
- The 10 minutes are read as a range of 5 minutes ending there, not as `offset 10m` on an instant selector: a rate missing for a minute leaves a stale marker, which an instant selector reads as no series and a range skips. A gap of up to 4 minutes, 10 minutes back, drops no pod.
- An identity whose pods are all younger has no sample: a rollout that replaces every pod within 10 minutes leaves none until the first new pod is past its start, and pods that live under 10 minutes (short Jobs) never have one.
- A container restarted inside its pod, and a pod that keeps its name when it is replaced (a StatefulSet's), carry on the same series: their start is not left out.

Nothing reads this rule but the held rule below.

### `k8s_sustain:workload_held_pod_cpu:cores`

```promql
max by (namespace, owner_kind, owner_name, container) (
  (
    quantile_over_time(0.2, k8s_sustain:workload_max_started_pod_cpu:cores[10m30s])
    and
    count_over_time(k8s_sustain:workload_max_started_pod_cpu:cores[10m30s]) == 11
  )
  or
  (
    quantile_over_time(0.1, k8s_sustain:workload_max_started_pod_cpu:cores[10m30s])
    and
    count_over_time(k8s_sustain:workload_max_started_pod_cpu:cores[10m30s]) == 10
  )
  or
  (
    min_over_time(k8s_sustain:workload_max_started_pod_cpu:cores[10m30s])
    and
    count_over_time(k8s_sustain:workload_max_started_pod_cpu:cores[10m30s]) == 9
  )
)
```

The CPU level the busiest started replica has held: the third-lowest of the last eleven one-minute values of the rule above, what it was at or above for 9 of the last 11 minutes. The CPU [surge](../concepts/recommendation-pipeline.md#surge) reads its max over the Policy's `surgeHold`, and the [surge watcher](../concepts/architecture.md#surge-watcher) its current value, so a spike the rule does not read starts no pass either.

| What the busiest started replica does | What the rule reads |
|---|---|
| A spike of up to 8 minutes (a cron, a cache warm-up, a collection burst) | Nothing more than before it |
| A step that stays, or a spike of 9 minutes or more | The new level, from its ninth minute |
| A ramp | The level of 8 minutes earlier |
| Up to 2 minutes of dip, or of missing samples | The level held around them |

The rule must stay after `workload_max_started_pod_cpu:cores` in its group. A rule evaluated earlier in the same evaluation has a sample at the evaluation's own timestamp, so `[10m30s]` holds eleven samples when none is missing, never ten or twelve, and the quantile at 0.2 of eleven samples is rank 2: the third-lowest itself, not a value interpolated between two.

A missing minute counts as a minute not held, which is why the expression has one branch per number of samples. Over ten samples the quantile at 0.2 would interpolate towards a spike of 8 minutes (and read 80% of it), and over nine it would return it; a level read once is then kept for the whole hold. So ten samples read the quantile at 0.1, between their two lowest, and nine read their lowest. Under nine samples there is no reading: an identity whose first pod has just passed its start would otherwise give its first minute as a level held.

Together with the rule above, a rise on running pods is read 9 minutes after it, and one that comes with a rollout about 19 minutes after a pod starts. Add up to a minute for the two rule groups, which are not evaluated at the same second.

### `k8s_sustain:node_size`

```promql
max by (node, node_size) (
  label_replace(
    label_join(
      count_values by (node) (
        "node_size_cores",
        round(max by (node) (kube_node_status_capacity{resource="cpu"}))
      )
      * on(node) group_left(node_size_gib)
      count_values by (node) (
        "node_size_gib",
        round(max by (node) (kube_node_status_capacity{resource="memory"}) / 2^30)
      ),
      "node_size", "c-", "node_size_cores", "node_size_gib"
    ),
    "node_size", "${1}Gi", "node_size", "(.+)"
  )
)
```

One series per node, of value 1, whose `node_size` label is the node's size: its `capacity.cpu` rounded to whole cores and its `capacity.memory` rounded to the nearest GiB, such as `8c-31Gi`. PromQL turns a value into a label only through `count_values`, so each part is counted per node and the two are joined. A node missing either capacity series has no size. The controller computes the same size from the Node object, and `hack/signalcontract` fails when the two disagree.

### `k8s_sustain:pod_node_size`

```promql
max by (namespace, pod, node_size) (
  (
    max by (namespace, pod, node) (kube_pod_info{node!=""})
    and on(namespace, pod)
    k8s_sustain:pod_workload{owner_kind="DaemonSet"}
  )
  * on(node) group_left(node_size)
  k8s_sustain:node_size
)
```

Maps each DaemonSet pod to the size of the node it runs on. Only a DaemonSet's Recommendation has one [variant](../concepts/recommendation-pipeline.md#variants) per node size, so a pod of any other kind has no row; an owner-name override keeps the DaemonSet kind, so an overridden DaemonSet pod is mapped too. Every per-size rule below joins it, and none records anything for a pod it does not map: a pod not scheduled yet, or on a node without a size.

### `k8s_sustain:workload_max_pod_cpu_by_node_size:cores`

```promql
max by (namespace, owner_kind, owner_name, container, node_size) (
  k8s_sustain:container_cpu_usage_by_workload:rate1m
  * on(namespace, pod) group_left(node_size)
  k8s_sustain:pod_node_size
)
```

[`workload_max_pod_cpu:cores`](#k8s_sustainworkload_max_pod_cpucores) per node size: the busiest pod of a DaemonSet among those on nodes of one size. The CPU usage signal reads it, at the same percentile and window, for that size's variant. It sits in the same group, so it is evaluated at the same 1m interval.

### `k8s_sustain:workload_max_pod_memory_by_node_size:bytes`

```promql
max by (namespace, owner_kind, owner_name, container, node_size) (
  k8s_sustain:container_memory_by_workload:bytes
  * on(namespace, pod) group_left(node_size)
  k8s_sustain:pod_node_size
)
```

[`workload_max_pod_memory:bytes`](#k8s_sustainworkload_max_pod_memorybytes) per node size.

### `k8s_sustain:workload_max_started_pod_cpu_by_node_size:cores`

```promql
max by (namespace, owner_kind, owner_name, container, node_size) (
  (
    k8s_sustain:container_cpu_usage_by_workload:rate1m
    and on(namespace, pod, container)
    last_over_time(k8s_sustain:container_cpu_usage_by_workload:rate1m[5m] offset 10m)
  )
  * on(namespace, pod) group_left(node_size)
  k8s_sustain:pod_node_size
)
```

[`workload_max_started_pod_cpu:cores`](#k8s_sustainworkload_max_started_pod_cpucores) per node size: the busiest pod of a DaemonSet among those past their start on nodes of one size.

### `k8s_sustain:workload_held_pod_cpu_by_node_size:cores`

```promql
max by (namespace, owner_kind, owner_name, container, node_size) (
  (
    quantile_over_time(0.2, k8s_sustain:workload_max_started_pod_cpu_by_node_size:cores[10m30s])
    and
    count_over_time(k8s_sustain:workload_max_started_pod_cpu_by_node_size:cores[10m30s]) == 11
  )
  or
  (
    quantile_over_time(0.1, k8s_sustain:workload_max_started_pod_cpu_by_node_size:cores[10m30s])
    and
    count_over_time(k8s_sustain:workload_max_started_pod_cpu_by_node_size:cores[10m30s]) == 10
  )
  or
  (
    min_over_time(k8s_sustain:workload_max_started_pod_cpu_by_node_size:cores[10m30s])
    and
    count_over_time(k8s_sustain:workload_max_started_pod_cpu_by_node_size:cores[10m30s]) == 9
  )
)
```

[`workload_held_pod_cpu:cores`](#k8s_sustainworkload_held_pod_cpucores) per node size, over the per-size started rule above, which it must stay after in its group. The CPU surge reads it, over the same hold, for that size's variant.

### `k8s_sustain:container_oom_kills_by_node_size`

```promql
k8s_sustain:container_oom_kills
* on(namespace, pod) group_left(node_size)
k8s_sustain:pod_node_size
```

Each OOM kill of a DaemonSet pod, with the size of the node it happened on. It is recorded at the evaluation that records the kill in [`container_oom_kills`](#k8s_sustaincontainer_oom_kills), in the same group, so a pod deleted since still counts for its size.

### `k8s_sustain:container_oom_kill_limit_by_node_size:bytes`

```promql
k8s_sustain:container_oom_kill_limit:bytes
* on(namespace, pod, container) group_left(node_size)
(k8s_sustain:container_oom_kills_by_node_size offset 3m > bool 0)
```

The [killed-at limit](#k8s_sustaincontainer_oom_kill_limitbytes) of each kill of a DaemonSet pod, under the size the kill was recorded with. The offset is that rule's.

### `k8s_sustain:workload_oom_by_node_size_24h`

```promql
sum by (namespace, owner_kind, owner_name, container, node_size) (
  sum_over_time(k8s_sustain:container_oom_kills_by_node_size[24h])
)
```

[`workload_oom_24h`](#k8s_sustainworkload_oom_24h) per node size: the kills of a DaemonSet's container on nodes of one size in the last 24h. A kill on one size floors the memory of that size's variant alone.

### `k8s_sustain:container_oom_limit_by_node_size_24h:bytes`

```promql
max by (namespace, owner_kind, owner_name, container, node_size) (
  max_over_time(k8s_sustain:container_oom_kill_limit_by_node_size:bytes[24h])
)
```

[`container_oom_limit_24h:bytes`](#k8s_sustaincontainer_oom_limit_24hbytes) per node size.

### `k8s_sustain:container_peak_memory_by_node_size_24h:bytes`

```promql
max by (namespace, owner_kind, owner_name, container, node_size) (
  k8s_sustain:pod_container_peak_memory_24h:bytes
  * on(namespace, pod) group_left(node_size)
  k8s_sustain:pod_node_size
)
```

[`container_peak_memory_24h:bytes`](#k8s_sustaincontainer_peak_memory_24hbytes) per node size: the highest [pod peak](#k8s_sustainpod_container_peak_memory_24hbytes) among a DaemonSet's live pods on nodes of one size. It reads the pod peaks already recorded, and scans no cAdvisor sample itself.

### `k8s_sustain:container_cpu_at_limit:cores`

```promql
max by (namespace, pod, container) (
  kube_pod_container_resource_limits{resource="cpu", container!="", container!="POD"}
  or
  kube_pod_init_container_resource_limits{resource="cpu", container!="", container!="POD"}
)
<= on(namespace, pod, container) group_left(owner_kind, owner_name)
k8s_sustain:container_cpu_usage_by_workload:rate1m / 0.95
```

The CPU limit a pod declares for a container, per (namespace, pod, container) with the identity's `owner_kind` and `owner_name`, at each minute the container's [one-minute rate](#k8s_sustaincontainer_cpu_usage_by_workloadrate1m) is at 95% of that limit or more, and nothing at the other minutes. A container held by its CPU quota reads within a few percent of it. A comparison keeps its left side, so the sample's value is the limit.

- **Throttling is not read.** A container that runs more threads than its limit has cores is throttled far below its limit, and a higher limit does not end that. Reading usage against the limit also needs no cAdvisor series the bundled scrape does not already keep.
- **The limit is the one the pod declares**, from kube-state-metrics, init containers (sidecars) included: no cAdvisor series the scrape keeps holds the CPU quota. A declared limit is raised before the kubelet applies it, and meanwhile usage is still held at the old one: at 83% of a limit raised by 1.2, so the container does not read as at the new limit. Only a raise of under 5% reads as reached before it is applied.
- **A container without a CPU limit has no series**, so it is never at its limit.

This rule is the first of the group `k8s_sustain.capped`.

### `k8s_sustain:container_cpu_capped_limit:cores`

```promql
last_over_time(k8s_sustain:container_cpu_at_limit:cores[4m30s])
and
count_over_time(k8s_sustain:container_cpu_at_limit:cores[4m30s]) >= 4
```

The CPU limit a container is [capped](../concepts/recommendation-pipeline.md#capped) at, per (namespace, pod, container) with the identity's labels, while it is capped: at its limit in 4 of the last 5 minutes. The value is the limit of the last of those minutes. The series has no sample while the container is not capped.

This rule must stay after the one it reads, in its group. The samples of a rule evaluated earlier in the same evaluation carry the evaluation's own timestamp, so `[4m30s]` holds five of them when none is missing, never four or six. A minute the rule above recorded nothing for, whether the container was under its limit or the rule was not evaluated, counts as a minute not at the limit.

Four minutes of five is sooner than the 9 of 11 [`workload_held_pod_cpu:cores`](#k8s_sustainworkload_held_pod_cpucores) asks of a level held, on purpose: a container at its limit is already slowed.

| The container | The rule records |
|---|---|
| uses 94% of its limit | Nothing |
| uses 96% of its limit, or more | The limit, from the fourth minute |
| is at its limit for 3 minutes | Nothing |
| is at its limit for 4 minutes of 5, a dip or a missing minute between them | The limit, while 4 of the last 5 minutes are at it |
| has its limit raised by 1.2, not yet applied | The old limit for one more minute, then nothing: never the new one |
| has its limit raised by 3%, not yet applied | The new limit |
| has no CPU limit | Nothing |

`charts/k8s-sustain/tests/promtool/container_cpu_capped_limit_test.yaml` pins each row, a sidecar declared as an init container, and the whole chain from cAdvisor's counter.

### `k8s_sustain:container_memory_capped_limit:bytes`

```promql
max by (namespace, pod, container) (
  container_spec_memory_limit_bytes{container!="", container!="POD", image!="", node!=""} > 0
)
<= on(namespace, pod, container) group_left(owner_kind, owner_name)
k8s_sustain:container_memory_by_workload:bytes / 0.9
```

The memory limit a container is [capped](../concepts/recommendation-pipeline.md#capped) at, per (namespace, pod, container) with the identity's labels, while it is capped: its [working set](#k8s_sustaincontainer_memory_by_workloadbytes) at 90% of the limit or more, at once. What is left is the margin before the kernel kills the container. The series has no sample while the container is not capped.

The limit is the one applied to the container, as cAdvisor reads it and as [`container_oom_kill_limit:bytes`](#k8s_sustaincontainer_oom_kill_limitbytes) does, not the one its pod declares: a limit raised and not yet applied by the kubelet is not the one the container is capped at. cAdvisor reports `0` for a container without a memory limit, which `> 0` leaves out. `max by` covers the moment a restarted container's old and new instance are both scraped.

`charts/k8s-sustain/tests/promtool/container_memory_capped_limit_test.yaml` pins a working set at 89% and at 91% of the limit, a container without a limit, a limit the pod declares before the kubelet applies it, a container that fills the raised limit too, a container restart, and the whole chain from cAdvisor's working set.

### `k8s_sustain:container_cpu_capped_limit_24h:cores`

```promql
max by (namespace, owner_kind, owner_name, container) (
  max_over_time(k8s_sustain:container_cpu_capped_limit:cores[24h])
)
```

The highest CPU limit a container was capped at in the last 24h, per (workload, container), as [`container_cpu_capped_limit:cores`](#k8s_sustaincontainer_cpu_capped_limitcores) recorded it. The CPU [capped](../concepts/recommendation-pipeline.md#capped) signal reads it as an instant vector, and raises the container's limit above it.

A limit is recorded only while the container is capped at it, so the rule has no sample 24h after the last time it was, and the raise ends then. A pod deleted since still counts: its samples carry its identity.

### `k8s_sustain:container_memory_capped_limit_24h:bytes`

```promql
max by (namespace, owner_kind, owner_name, container) (
  max_over_time(k8s_sustain:container_memory_capped_limit:bytes[24h])
)
```

The highest memory limit a container was capped at in the last 24h, per (workload, container), as [`container_memory_capped_limit:bytes`](#k8s_sustaincontainer_memory_capped_limitbytes) recorded it: the memory [capped](../concepts/recommendation-pipeline.md#capped) signal's input, read as the CPU one is.

### `k8s_sustain:container_cpu_capped_limit_by_node_size:cores`

```promql
k8s_sustain:container_cpu_capped_limit:cores
* on(namespace, pod) group_left(node_size)
k8s_sustain:pod_node_size
```

The [capped-at CPU limit](#k8s_sustaincontainer_cpu_capped_limitcores) of each capped pod of a DaemonSet, with the size of the node the pod runs on. It is recorded while the pod is capped, after the rule it reads in the same group, so a pod replaced since still counts for its size. A pod of another kind has no series.

### `k8s_sustain:container_memory_capped_limit_by_node_size:bytes`

```promql
k8s_sustain:container_memory_capped_limit:bytes
* on(namespace, pod) group_left(node_size)
k8s_sustain:pod_node_size
```

The [capped-at memory limit](#k8s_sustaincontainer_memory_capped_limitbytes) of each capped pod of a DaemonSet, with the size of the node the pod runs on.

### `k8s_sustain:container_cpu_capped_limit_by_node_size_24h:cores`

```promql
max by (namespace, owner_kind, owner_name, container, node_size) (
  max_over_time(k8s_sustain:container_cpu_capped_limit_by_node_size:cores[24h])
)
```

[`container_cpu_capped_limit_24h:cores`](#k8s_sustaincontainer_cpu_capped_limit_24hcores) per node size: the highest CPU limit a DaemonSet's container was capped at on nodes of one size in the last 24h. The CPU capped signal reads it for that size's variant.

### `k8s_sustain:container_memory_capped_limit_by_node_size_24h:bytes`

```promql
max by (namespace, owner_kind, owner_name, container, node_size) (
  max_over_time(k8s_sustain:container_memory_capped_limit_by_node_size:bytes[24h])
)
```

[`container_memory_capped_limit_24h:bytes`](#k8s_sustaincontainer_memory_capped_limit_24hbytes) per node size.

`charts/k8s-sustain/tests/promtool/capped_limit_by_node_size_test.yaml` pins the four per-size rules: each size holds the limit its own pods were capped at, a replaced pod's included, and a workload of another kind has no per-size series.

## Customising

The chart exposes the rules via `prometheusRule.groups` in `values.yaml`. Override individual rules to adapt to your environment, but keep names stable — the recommender queries by name — and keep each rule a signal reads to its [contract](#signal-contracts): the same labels, interval and source series.

## See also

- [Metrics](metrics.md) — controller self-metrics (distinct from these recording rules).
