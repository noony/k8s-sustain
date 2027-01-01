# Local end-to-end testing

This guide walks through the `Makefile.scenarios` harness — a one-command
way to bring up a kind cluster, install k8s-sustain, and run synthetic
workload scenarios that exercise `Ongoing`-mode pod recycling end-to-end.

## Prerequisites

- Docker
- [`kind`](https://kind.sigs.k8s.io/)
- `kubectl`
- `helm` >= 3.10

`make test-kind-up` installs the in-cluster dependencies for you:

- **cert-manager** — required by the k8s-sustain admission webhook to issue
  its serving cert.
- **metrics-server** (patched with `--kubelet-insecure-tls` so it works
  against kind's self-signed kubelet certs) — required by the `hpa`
  scenario.

## Quick start

```bash
make test-kind-up                       # ~3-5 min the first time
make test-scenario-steady               # apply the scenario
sleep 11m                               # wait for WINDOW + reconcile slack
make test-scenario-status               # see the table
make test-kind-down                     # tear it all down
```

## Make targets

`make test-help` lists every harness target.

| Target | What it does |
|---|---|
| `test-kind-up` | Create (or reuse) the kind cluster, install cert-manager and metrics-server, build and load the image, `helm upgrade --install` k8s-sustain with debug logging |
| `test-kind-down` | Delete the kind cluster |
| `test-reboot` | Clean every scenario and Policy, uninstall the release, then run `test-kind-up` again |
| `test-scenario-<name>` | Apply one scenario from the [catalog](#scenario-catalog) |
| `test-scenario-all` | Apply every scenario back-to-back (`WAIT` pauses between them), except those that fill the node ([`resize-deferred`](#resize-deferred)) |
| `test-scenario-clean` | Delete every `scenario-*` namespace, its Policy, and the scenarios' PriorityClasses |
| `test-scenario-status` | Current vs. recommended table (`hack/scenarios/status.sh`) |
| `test-scenario-watch` | List pods in every scenario namespace |
| `test-scenario-logs` | Tail controller, webhook and dashboard logs |

## Context safety

Every `test-scenario-*` target refuses to run unless the current kubectl
context is `kind-k8s-sustain` (i.e. the cluster `make test-kind-up` just
created). This is a guardrail against accidentally applying scenario
manifests to a real cluster.

To override (e.g. when you renamed the cluster, or you really know what
you're doing):

```bash
SKIP_CONTEXT_CHECK=1 make test-scenario-steady
```

## Tunable variables

| Variable               | Default                  | Notes                                                       |
| ---------------------- | ------------------------ | ----------------------------------------------------------- |
| `WINDOW`               | `10m`                    | Policy `window` value, templated into each scenario YAML.  |
| `RECONCILE`            | `30s`                    | Controller `--reconcile-interval`, set via helm `--set`.   |
| `RESIZE_DEFERRED_TIMEOUT` | `1m`                  | Controller `--resize-deferred-timeout`, set via helm `--set`. Short, so [`resize-deferred`](#resize-deferred) shows its eviction quickly. |
| `SURGE_TRIGGER`        | `true`                   | Controller `--surge-trigger`, set via helm `--set`. `false` leaves every rise to the reconcile interval. |
| `TEST_IMG`             | `k8s-sustain:dev`        | Image built and loaded into kind.                          |
| `MAINTENANCE_START`    | 20 minutes from now      | When the window of [`maintenance-window`](#maintenance-window) opens, `HH:MM` in UTC. |
| `WAIT`                 | `0`                      | Optional pause between scenarios in `test-scenario-all`. Scenarios are isolated by namespace and don't interfere; only set this if you want staggered apply timing. |
| `CLUSTER_NAME`         | `k8s-sustain`            | Kind cluster name (context becomes `kind-<name>`).         |
| `CERT_MANAGER_VERSION` | `v1.16.2`                | cert-manager chart version installed by `test-kind-up`.    |
| `METRICS_SERVER_URL`   | upstream `latest` `components.yaml` | metrics-server manifest applied by `test-kind-up`.  |
| `SKIP_CONTEXT_CHECK`   | unset                    | Set to `1` to bypass the kubectl-context guard.             |

## Workload generator

Each scenario runs a small Python load generator (`python:3.12-alpine`)
shipped as a ConfigMap. The generator allocates a fixed amount of memory
and busy-loops a tunable fraction of one core, controlled by env vars:

- `LOAD_DUTY` — fraction of one core to consume (e.g. `0.20` ≈ 200 mCPU).
- `LOAD_MEM_MB` — MiB to allocate and keep resident.
- `LOAD_PHASES` — `"duty:secs,duty:secs,..."` schedule, used by `stepped`
  to alternate between low and high load and by `surge` to rise once.

A few scenarios ship a generator of their own: the OOM ones a quiet baseline
then a burst, [`cpu-at-limit`](#cpu-at-limit) processes that burn a fixed CPU
time each second, [`memory-near-limit`](#memory-near-limit) an allocation
that grows a MiB at a time.

This replaces `polinux/stress` because Kubernetes requires
`requests.cpu <= limits.cpu`, so we cannot cgroup-throttle `stress`'s
full-core workers below the request — the partial-load Python loop lets
us pick any fractional CPU usage we want without violating that.

## Scenario catalog

### `steady`

Single Deployment producing ~200m CPU and ~100MiB memory. Initial requests
are deliberately oversized at `500m / 256Mi`.

**Expected:** CPU request drops to ~`220m`, memory request drops to
~`128Mi`, within `WINDOW + reconcile_interval`.

### `overprovisioned`

Same shape as `steady` but with extreme oversizing: `300m / 512Mi`
requests for ~`50m / 40Mi` of usage.

**Expected:** Aggressive downsizing — CPU to ~`55m`, memory to ~`50Mi`.

### `underprovisioned`

Initial requests `50m / 32Mi`, *no limits*, actual usage ~`300m / 200Mi`.

**Expected:** CPU request grows to ~`330m`, memory to ~`230Mi`.

### `stepped`

Single Deployment whose load alternates between ~`100m` (5 min) and
~`400m` (5 min), driven by `LOAD_PHASES=0.10:300,0.40:300`.

**Expected:** The recommender lands at ~`110m` during the low phase, then
upsizes to ~`440m` once the high phase dominates the percentile window.
The controller recycles the pod each time, exercising the second-recycle
path that uniform-load scenarios cannot reach.

Run this one with `WINDOW=2m`. The percentile window must be shorter than a
5-minute phase, otherwise it always contains the whole high phase and the
recommendation correctly stays pinned near `440m` for the entire run:

```bash
make test-scenario-stepped WINDOW=2m
```

The [surge](../concepts/recommendation-pipeline.md#surge) plays no part here:
a 5-minute phase is not a level held for 9 minutes, and its hold is never
longer than the window.

### `surge`

Three Deployments under one Policy whose CPU percentile is `20` and whose CPU
`surgeHold` is `30m`. A percentile that low follows a rise only once it fills
80% of the samples, so only the
[surge](../concepts/recommendation-pipeline.md#surge) can raise a request
here. Times are minutes after a pod starts:

| Deployment | Load | Expected CPU request |
|---|---|---|
| `step` | ~`100m`, ~`400m` from minute 20 to 35, then ~`100m` | ~`110m`; ~`440m` from about minute 30; still ~`440m` after the load drops; back to ~`110m` in one step about 30 minutes after it dropped |
| `spike` | ~`100m`, ~`400m` from minute 20 to 26, then ~`100m` | ~`110m` throughout: 6 minutes are not a level held |
| `busy-start` | ~`400m` for its first 9 minutes, then ~`100m` | ~`110m` once settled, and still ~`110m` through a restart |

Run it with a window longer than the run. The hold is never longer than the
window, and over the default `WINDOW=10m` the percentile follows a rise by
itself:

```bash
make test-scenario-surge WINDOW=24h
```

`busy-start` shows that a pod's start is not read as a rise. Its very first
request is ~`440m`, a few minutes after minute 10: that is the percentile,
while its busy start is nearly all it has run. Once it has settled at
~`110m`, about 25 minutes in, restart it and watch the request stay there
while the new pod is busy:

```bash
kubectl -n scenario-surge rollout restart deployment/busy-start
```

The trace says which signal set each request. The `surge` stage holds the
level read, the hold it was read over and whether it set the request; it is
absent until a pod has run for about 19 minutes:

```bash
kubectl get wlrec -n scenario-surge deployment-step \
  -o jsonpath='{.status.trace.stress.cpu.request[?(@.stage=="surge")]}'
```

For `step` it reads ~`400m` with `determined: "true"` from about minute 30;
for `spike` and `busy-start` it never reads above ~`100m`.

The [surge watcher](../concepts/architecture.md#surge-watcher) starts the
pass that raises `step`, about a minute after the level is read. The harness
reconciles every 30 seconds, which hides it: install with a production
interval to see it, and with the trigger off to compare.

```bash
make test-kind-up RECONCILE=5m                       # the trigger on
make test-kind-up RECONCILE=5m SURGE_TRIGGER=false   # every rise waits for the interval
```

With the trigger on, the controller logs `Surge trigger sent` with the Policy
and counts the pass in `k8s_sustain_surge_triggers_total`.

### `cpu-at-limit`

One Deployment with two containers, under a Policy that keeps the CPU limit
(`keepLimit`) and gives the CPU request no headroom. It shows a limit raised
for a [capped](../concepts/recommendation-pipeline.md#capped) container, and
only for one.

| Container | Load | Expected |
|---|---|---|
| `busy` | always runnable, under a `200m` limit: it uses its whole limit, whatever it is | limit `240m`, `288m`, `346m`, then `400m` and no further; the request follows usage, ~`200m` then each limit in turn |
| `threaded` | four processes that each burn 60ms of CPU at the top of every second, ~`240m`, under a `500m` limit | throttled in about half of its periods, never capped: limit `500m`, request ~`240m` |

The first step comes about 10 minutes after the pod starts, once the workload
is old enough to be recommended, and the next ones about 5 minutes apart:
each needs the container at its new limit for 4 of 5 minutes. `busy`'s limit
stops at twice the `200m` it declares. It can end a few millicores above
`400m` when its usage reads above its limit: the request then lands above the
limit and the guard lifts the limit to it.

The scenario needs [in-place resize](../concepts/in-place-updates.md): a
change to limits alone never evicts a pod.

```bash
# keepLimit 200m, then capped: cappedAtLimit is the limit before it, and
# bounded: ceiling once it reads 400m
kubectl get wlrec -n scenario-cpu-at-limit deployment-stress \
  -o jsonpath='{.status.trace.busy.cpu.limit}'

# keepLimit 500m alone
kubectl get wlrec -n scenario-cpu-at-limit deployment-stress \
  -o jsonpath='{.status.trace.threaded.cpu.limit}'

# nr_throttled grows by 4 or 5 a second
kubectl exec -n scenario-cpu-at-limit deploy/stress -c threaded -- cat /sys/fs/cgroup/cpu.stat
```

The [surge watcher](../concepts/architecture.md#surge-watcher) starts a pass
each time `busy` is capped at a new limit. The last one, at `400m`, raises
nothing, and none follows it. As for [`surge`](#surge), install with
`RECONCILE=5m` to see it.

### `memory-near-limit`

One Deployment under a Policy that keeps the memory limit (`keepLimit`) and
gives the memory request no headroom. The container holds 100MiB, then 1MiB
more every minute up to 150MiB, about 8Mi of interpreter on top, under a
`128Mi` limit: left alone it is killed about 20 minutes after it starts.

**Expected**, in minutes after the pod starts:

- About minute 8 the working set passes 90% of `128Mi`: the container is
  [capped](../concepts/recommendation-pipeline.md#capped).
- About minute 10, once the workload is old enough to be recommended, the
  limit is raised to ~`154Mi`.
- About minute 30 the working set passes 90% of ~`154Mi`, and the limit is
  raised to ~`184Mi` within a minute or two.
- From minute 50 the working set stays at ~`158Mi`, 86% of the limit: nothing
  more is raised.
- The container is never killed: `RESTARTS` stays `0`.

The scenario needs [in-place resize](../concepts/in-place-updates.md):
without it the raise waits for the pod's replacement, and the kill comes
first.

```bash
kubectl get pods -n scenario-memory-near-limit

# keepLimit 128Mi, then capped with cappedAtLimit 128Mi (later ~154Mi)
kubectl get wlrec -n scenario-memory-near-limit deployment-stress \
  -o jsonpath='{.status.trace.stress.memory.limit}'

kubectl get pod -n scenario-memory-near-limit -l app=stress \
  -o jsonpath='{.items[0].spec.containers[0].resources}{"\n"}'

# how much the generator holds
kubectl logs -n scenario-memory-near-limit deploy/stress --tail=1
```

### `hpa`

Single Deployment with `requests.cpu: 500m`, actual usage ~`150m`, plus
an `autoscaling/v2` HPA targeting 60% CPU utilization (min 1 / max 5).

**Expected:** Recommender shrinks requests to ~`165m`. Once shrunk, HPA's
effective utilization jumps above 60% and replicas scale up. Validates
the interaction between right-sizing and the HPA.

### `hpa-coordinated`

Same Deployment and HPA as `hpa` (`500m` request, ~`150m` usage, 60% target)
with `autoscalerCoordination.enabled: true`.

**Expected:** the CPU request is sized with the overhead formula,
`base × (110 / 60)` ≈ 1.83× — ~`300–350m` instead of ~`165m`. Utilization stays
near 50%, below the HPA target, so replicas stay at 1. The Workloads page shows
the **Coordinated** badge. See
[Autoscaler coordination](../concepts/autoscaler-coordination.md).

### `hpa-replica-anchor`

`hpa-coordinated` plus `replicaBudgetAnchor: 0.10`, pre-scaled to 6 replicas
(HPA min 1 / max 5). The anchor's target is `round(1 + 0.1 × 4) = 1` replica,
so while the Deployment runs more replicas the CPU request gets up to a 2×
bump on top of the overhead formula.

**Expected:** usually indistinguishable from `hpa-coordinated`. The HPA
scales 6 → 1 within ~9 minutes, before the 10-minute workload-age gate lets
the first recommendation compute, so the replica factor is `1.0` by then. To
observe the bump, keep the HPA scaled out past the gate (more load, or
`behavior.scaleDown.stabilizationWindowSeconds` above 600).

### `init-containers`

Single Deployment whose pod template includes:

- a regular container `app` (CPU `500m`, ~`200m` actual usage),
- a classic init container `migrate` that exits in ~5 seconds,
- a sidecar init container `log-shipper` (`restartPolicy: Always`,
  ~`50m` actual usage).

**Expected:** `app` and `log-shipper` receive recommendations
(`kubectl get wlrec -n scenario-init-containers -o yaml`). Drift in either
triggers a pod recycle: in place on k8s ≥ 1.33. On an older cluster the
pod, the Deployment's only Ready one, is kept unless the policy sets
`eviction.lastReadyPod: Evict` (see [`single-replica`](#single-replica)).

`migrate` receives **no** recommendation: a ~5-second lifetime leaves no
usage series in Prometheus for the recommender to read. Even if it had one,
drift there could not trigger a recycle — the container has already exited
while the pod is Running.

Inspect the `container_kind` label on emitted gauges:

```bash
kubectl get --raw \
  /api/v1/namespaces/k8s-sustain/services/k8s-sustain-metrics:8080/proxy/metrics \
  | grep 'k8s_sustain_recommended_cpu_cores{.*container_kind="init"'
```

### `cronjob`

Single CronJob (`schedule: "*/2 * * * *"`) running for ~90s per invocation
with steady ~200m CPU / ~100MiB memory load. Initial requests are
deliberately oversized at `500m / 256Mi`. `Ongoing` mode is enabled for
CronJobs.

**Expected:** the CronJob spec is **never modified** (no GitOps drift).
Currently-running job pods are resized in place via the `pods/resize`
subresource when the cluster supports it; otherwise they finish on their
existing resources. New runs (every two minutes) spawn with updated
requests injected by the webhook at admission. After
`WINDOW + reconcile_interval` the CPU request drops to ~`220m` and
memory to ~`120Mi`: a 90-second run's working set stays near `104Mi`, below
the `111Mi` the same load settles at in a long-lived pod.

```bash
# CronJob spec is unchanged across reconciles (no controller patches)
kubectl get cronjob -n scenario-cronjob job \
  -o jsonpath='{.spec.jobTemplate.spec.template.spec.containers[0].resources}'
# The current recommendation is exposed via WorkloadRecommendation
kubectl get wlrec -n scenario-cronjob cronjob-job -o yaml
# Inspect a running job pod — its container resources reflect the latest reco
kubectl get pod -n scenario-cronjob -l batch.kubernetes.io/job-name -o yaml \
  | grep -A4 'resources:'
```

This scenario also exercises the Pod → Job → CronJob recording-rule
chain — without it, `owner_kind="CronJob"` would have no metrics and the
recommendation would never compute.

### `cronjob-long-running`

CronJob with a 12-minute pod runtime (every 15 minutes,
`concurrencyPolicy: Forbid`). Initial requests are oversized at
`500m / 256Mi`. Run with `WINDOW=2m RECONCILE=30s` so the controller has
time to land at least one recommendation while a single run is still
alive.

**Expected:** the **same pod** is resized in place via the `pods/resize`
subresource as the controller reconciles. The container's
`spec.containers[0].resources` change without a restart — verify
`status.containerStatuses[0].restartCount` stays at `0`. This is the
scenario that exercises the in-place resize path on a `restartPolicy:
Never` Job pod (k8s ≥ 1.35).

```bash
POD=$(kubectl get pod -n scenario-cronjob-long-running -l app=stress \
  --field-selector status.phase=Running \
  -o jsonpath='{.items[0].metadata.name}')
kubectl get pod -n scenario-cronjob-long-running $POD \
  -o jsonpath='{.spec.containers[0].resources}{"\n"}'
sleep 60
kubectl get pod -n scenario-cronjob-long-running $POD \
  -o jsonpath='{.spec.containers[0].resources}{"\n"}'
kubectl get pod -n scenario-cronjob-long-running $POD \
  -o jsonpath='{.status.containerStatuses[0].restartCount}{"\n"}'
```

### `cronjob-overprovisioned`

CronJob analogue of the `overprovisioned` Deployment scenario. Initial
requests `300m / 512Mi`, actual per-run usage ~`50m / 40Mi` for ~90s.

**Expected:** Aggressive downsizing — CPU to ~`55m`, memory to ~`50Mi`,
observed on each new run's pod (webhook-injected). The CronJob spec
itself is unchanged.

### `job`

A standalone `batch/v1` Job (no CronJob owner) with one ~5-minute run,
under `job: OnCreate`. Exercises the webhook's `Pod → Job` resolution: the
controller computes and caches the recommendation, and the webhook injects
it into the next run's pod. Under `OnCreate` the running pod is never touched
(`job: Ongoing` would resize it in place, never evict it).

**Expected:** First run starts with the original `500m / 256Mi` requests
(no history yet); the webhook creates a cold-start stub
`WorkloadRecommendation` (`job-oneshot`). Re-apply the Job after `WINDOW`
elapses — once the controller has filled the stub, the new run's pod is
injected with the percentile-based recommendation (~`55m / 39Mi`).

The re-applied Job object is only seconds old, but the 10-minute
workload-age gate keys on the earlier of the Job's creation time and its
`WorkloadRecommendation`'s, so the cached object carries the identity's age
across runs.

```bash
kubectl delete job oneshot -n scenario-job --ignore-not-found
make test-scenario-job
kubectl get pod -n scenario-job -l app=stress \
  -o jsonpath='{.items[0].spec.containers[0].resources}{"\n"}'
```

**Once the run has left the window.** A finished run's CPU samples leave
`WINDOW` before its memory samples do. A reconcile in between has data for
memory alone: it recomputes memory and
[keeps the stored CPU request](../concepts/workload-recommendations.md#a-resource-without-data),
whose trace then ends with a `retained` stage. Once memory has left too, the
outcome is `NoData` and the whole Recommendation is kept. Re-apply the Job at
either point: the new run must be admitted with both the CPU and the memory
Recommendation, never with the template's `500m` beside a recommended memory.

```bash
# Wait for the run's CPU samples to leave WINDOW: the CPU trace ends with
# "retained" while memory is still computed, or the outcome is NoData.
kubectl get wlrec -n scenario-job job-oneshot \
  -o jsonpath='{.status.outcome}{" "}{.status.containers.stress}{"\n"}{.status.trace.stress.cpu.request[-1:]}{"\n"}'
kubectl delete job oneshot -n scenario-job --ignore-not-found
make test-scenario-job
kubectl get pod -n scenario-job -l app=stress \
  -o jsonpath='{.items[0].spec.containers[0].resources}{"\n"}'
```

### `coldstart`

A standalone Job with a fixed name (`etl`, `job: OnCreate`) that runs ~90s
and is TTL-deleted 30s later, so its whole lifetime fits between two
reconciles at the default 5m interval. Exercises
[cold-start stub recommendations](../concepts/workload-recommendations.md#cold-start-stub-recommendations):
the webhook creates the `WorkloadRecommendation` at the first admission, and
the controller keeps recomputing it from its work-list even though it never
sees the Job alive.

The harness installs with `RECONCILE=30s`, which does catch the Job alive.
To see the stub as the only writer, reinstall with
`make test-kind-up RECONCILE=5m`.

**Expected:**

1. First run: admitted at `500m / 256Mi`; `job-etl` appears with no
   `status.containers` (no history yet).
2. Re-run the Job a few times, spaced out, until the identity has history:

    ```bash
    kubectl delete job etl -n scenario-coldstart --ignore-not-found
    make test-scenario-coldstart
    ```

3. `status.containers` fills with a real recommendation, and the next run's pod
   is admitted with it (~`55m / ~35Mi`).

```bash
kubectl get wlrec -n scenario-coldstart job-etl \
  -o jsonpath='{.status.containers}{"\n"}'
kubectl get pod -n scenario-coldstart -l app=etl \
  -o jsonpath='{.items[0].spec.containers[0].resources}{"\n"}'
```

### `statefulset`

Three-replica StatefulSet (`web-0`, `web-1`, `web-2`) with deliberately
oversized requests (`500m / 256Mi`) and ~`200m / ~100Mi` of actual load.

**Expected:**

- After `WINDOW + reconcile_interval` the controller recycles all three
  pods. On Kubernetes ≥ 1.33 this is in-place via `/resize`; on older
  versions it is eviction.
- In the eviction path, pods are evicted in **descending ordinal order**:
  `web-2 → web-1 → web-0`, matching the StatefulSet controller's update
  semantics. Inspect with:

  ```bash
  kubectl get events -n scenario-statefulset \
    --sort-by=.lastTimestamp | grep -E 'Evicted|Killing|Recycled'
  ```

- The full 3-pod recycle finishes in roughly one reconcile cycle. The
  recycle wait keys on pod UID, not name (the StatefulSet controller reuses
  names across replacements); if each pod instead blocks for the full
  `--recycle-replacement-timeout` (5 min default), that wait is broken.
  Watch the controller log:

  ```bash
  kubectl logs -n k8s-sustain deploy/k8s-sustain --since=5m \
    | grep -E 'evict|recycle|replacement'
  ```

- The CPU request drops to ~`220m` and memory to ~`128Mi` on every
  replacement pod. Confirm uniformly across ordinals:

  ```bash
  for i in 0 1 2; do
    kubectl get pod -n scenario-statefulset web-$i \
      -o jsonpath='{.spec.containers[0].resources}{"\n"}'
  done
  ```

### `custom-name`

Single Deployment named `stress`, same shape as `steady` (`500m / 256Mi`
requests, ~`200m / ~100Mi` actual usage), but its pod template carries
`k8s.sustain.io/owner-name: renamed-app` — overriding its
Prometheus/recommendation identity to `Deployment/renamed-app`. Validates the
identity-rename override (see
[Standalone Pods & Identity Grouping](standalone-pods-and-grouping.md)): the
Deployment's own name is never used for Prometheus queries or the
`WorkloadRecommendation`.

**Expected:**

- Prometheus maps the pod to the override identity, read from its
  annotation through `kube_pod_annotations`: every row has
  `owner_kind="Deployment"` and `owner_name="renamed-app"`. Confirm
  (`make port-forward` serves Prometheus on `:9090`):

  ```bash
  curl -s localhost:9090/api/v1/query \
    --data-urlencode 'query=k8s_sustain:pod_workload{namespace="scenario-custom-name"}'
  ```

- The `WorkloadRecommendation` is named by the override identity
  (`deployment-renamed-app`), not by the Deployment's own name
  (`deployment-stress` never exists):

  ```bash
  kubectl get workloadrecommendation -n scenario-custom-name
  ```

- After `WINDOW + reconcile_interval`, CPU request drops to ~`220m` and
  memory to ~`128Mi` (identical target to `steady`, since the load profile
  and `resourcesConfigs` match) — and the recommendation is only queryable
  under the renamed identity (`make port-forward` serves the dashboard on
  `:8090`):

  ```bash
  curl -s localhost:8090/api/workloads/scenario-custom-name/Deployment/renamed-app
  ```

### `bare-pod`

A standalone `Pod` with no `ownerReferences`, simulating Airflow's
`KubernetesPodOperator`. The policy and `k8s.sustain.io/owner-name: etl-daily`
annotations sit on the Pod itself, and the Policy sets
`update.types.pod: Ongoing`. Requests `500m / 256Mi`, usage ~`200m / ~100Mi`.

**Expected:**

- Prometheus maps the pod to `owner_kind="Pod"`, `owner_name="etl-daily"`
  in `k8s_sustain:pod_workload`, read from its annotation through
  `kube_pod_annotations`.
- After the 10-minute workload-age gate, the controller caches a
  `WorkloadRecommendation` (`pod-etl-daily`); a later pod with the same
  `owner-name` is injected from it at admission.
- On k8s ≥ 1.33 the running pod is **resized in place, never evicted**: same
  UID, CPU request comes down toward ~`220m`. A memory decrease the kubelet
  reports `Infeasible`/`Deferred` is skipped, never turned into an eviction.
  Below 1.33 the pod keeps `500m / 256Mi`. (The scenario pod defaults to
  `restartPolicy: Always`; real `KubernetesPodOperator` pods use `Never`,
  which resizes only from k8s 1.35.)

```bash
curl -s localhost:9090/api/v1/query \
  --data-urlencode 'query=k8s_sustain:pod_workload{namespace="scenario-bare-pod"}'
kubectl get pod -n scenario-bare-pod etl-daily-run-1 \
  -o jsonpath='{.metadata.uid}{" "}{.spec.containers[0].resources.requests}{"\n"}'
kubectl get wlrec -n scenario-bare-pod pod-etl-daily -o yaml
```

### `oom-kill`

Single-container Deployment that quietly holds ~30Mi for 60 s, then attempts
to allocate 120Mi against a 96Mi cgroup memory limit — the kernel kills the
container, Kubernetes restarts it, and the cycle repeats.

**Expected:**

- `kubectl get pods -n scenario-oom-kill` shows `OOMKilled` in the last
  termination reason and a growing restart count.
- `k8s_sustain:workload_oom_24h{owner_name="stress"}` becomes positive.
- Memory recommendation **does not shrink** despite most samples being
  quiet (~30Mi). The OOM-aware floor pulls it to
  `max(kernel high-water peak, OOM-time cgroup limit × 1.20)` plus headroom —
  i.e. ≥ ~115Mi before headroom.
- `k8s_sustain_oom_floor_applied_total{owner_name="stress"}` increments on
  each reconcile while the OOM is within the 24 h window, and the
  `WorkloadRecommendation`'s `status.trace.stress.memory.request` holds an
  `oomFloor` stage with the fact `determined: "true"`.

```bash
kubectl get wlrec -n scenario-oom-kill deployment-stress -o yaml
kubectl get --raw \
  /api/v1/namespaces/k8s-sustain/services/k8s-sustain-metrics:8080/proxy/metrics \
  | grep 'k8s_sustain_oom_floor_applied_total'
```

### `oom-kill-keep-limit`

The `oom-kill` workload under a Policy that keeps the memory limit
(`keepLimit`), with a smaller burst: above the 96Mi limit, but below the limit
raised after the first kill (about 133Mi), so the container stops being
killed once the limit follows the request. The OOM floor lifts the memory
request above the limit the container keeps, so the limit has to follow it.
The working set then stays under 90% of the raised limit, so the container is
not [capped](../concepts/recommendation-pipeline.md#capped) at it and the
guard alone sets the limit.

**Expected:**

- The `WorkloadRecommendation` holds a memory limit equal to the memory
  request, and `status.trace.stress.memory.limit` ends with a `guard` stage
  after `keepLimit`.
- The pod is resized (or replaced) with that limit instead of being rejected
  for a request above its limit, and the OOM kills stop.

```bash
kubectl get wlrec -n scenario-oom-kill-keep-limit deployment-stress -o yaml
```

### `qos-change`

3-replica Deployment whose containers start as **Guaranteed QoS** —
`requests == limits` for both CPU (`500m`) and memory (`256Mi`) — with
~`200m / 100Mi` of actual load per pod, protected by a PodDisruptionBudget
with `minAvailable: 2`. The policy removes the CPU limit (`noLimit: true`)
and sets a 1.5× memory limit ratio, so the recommendation breaks the
`requests == limits` equality: applying it would flip the pods to
Burstable, which Kubernetes forbids through the `/resize` subresource.

**Expected (k8s ≥ 1.33):**

- Each in-place resize is rejected as `Invalid` by the API server (QoS
  class change). This is a *per-pod* rejection — in-place mode stays
  enabled for every other workload.
- The controller falls back to **eviction**: pods are replaced (new
  name/UID) rather than resized, one at a time — after each eviction the
  recycle loop waits for the replacement to become Ready before evicting
  the next pod, so the PDB's `minAvailable: 2` holds throughout. An
  eviction blocked by the PDB (429) is skipped and retried on the next
  reconcile.
- The replacement pods run `Burstable` with CPU request ~`220m` (no limit)
  and memory request ~`120Mi` (limit ~`180Mi`).

```bash
# Guaranteed before the recycle, Burstable after
kubectl get pod -n scenario-qos-change -l app=stress \
  -o jsonpath='{range .items[*]}{.metadata.name}{": "}{.status.qosClass}{"\n"}{end}'
# the per-pod Invalid rejection and the eviction fallback
kubectl logs -n k8s-sustain deploy/k8s-sustain \
  | grep -E 'rejected as invalid|falling back to eviction'
# PDB status during the recycle: disruptionsAllowed flips between 1 and 0,
# at least 2 pods stay Ready
kubectl get pdb -n scenario-qos-change stress -o wide
```

On clusters without in-place support (< 1.33) the scenario still converges —
stale pods are evicted directly — but the interesting branch (the `Invalid`
rejection on `/resize`) is never exercised.

### `quota-reject`

3-replica Deployment, **no PodDisruptionBudget**, requesting `100m` CPU per
pod for ~`300m` of load, in a namespace whose ResourceQuota allows `400m` of
CPU requests: room for the three pods as deployed, not for one of them at the
recommended ~`330m`.

**Expected:**

- **No pod is resized or evicted.** All three keep serving on their original
  `100m` request.
- The workload is **Drifted** (3 stale pods of 3), with `no quota room` beside
  it in the dashboard, and not Blocked: no Warning event, and the policy stays
  `Ready`.
- A pod deleted by hand comes back on `100m`: the webhook admits it on its
  template, with the reason `over-quota` in its log.

```bash
# three pods, still at 100m
kubectl get pods -n scenario-quota-reject -l app=stress \
  -o custom-columns=NAME:.metadata.name,CPU:.spec.containers[0].resources.requests.cpu,PHASE:.status.phase
# why the controller leaves them alone
kubectl logs -n k8s-sustain deploy/k8s-sustain --since=5m | grep 'no room'
# a new pod starts on its template
kubectl delete pod -n scenario-quota-reject "$(kubectl get pods \
  -n scenario-quota-reject -l app=stress -o jsonpath='{.items[0].metadata.name}')"
kubectl logs -n k8s-sustain deploy/k8s-sustain-webhook --since=5m | grep over-quota
```

Raise the quota and the workload converges, one pod at a time. The pods are
Burstable and the policy sets every limit equal to its request, which would
make them Guaranteed: the `/resize` subresource refuses a QoS class change, so
the controller evicts on every Kubernetes version.

```bash
kubectl patch resourcequota -n scenario-quota-reject cpu-requests \
  --type merge -p '{"spec":{"hard":{"requests.cpu":"2"}}}'
```

### `maintenance-window`

Two Deployments under a policy with two
[maintenance windows](../concepts/update-modes.md#maintenance-windows): one
always open that allows only increases in place, and one of 30 minutes that
allows everything. The second opens 20 minutes after the scenario is applied:
the harness writes its start, in UTC, in place of `__MAINTENANCE_START__`. Set
`MAINTENANCE_START=HH:MM` to choose another.

| Deployment | Pods | What the recommendation asks for |
|---|---|---|
| `evicted` | 3, `300m / 256Mi` with equal limits, for ~`100m` of load | lower requests and no limits. The pods would go from Guaranteed to Burstable, which `/resize` refuses, so it takes an eviction |
| `restarting` | 1, `100m / 64Mi`, for ~`300m` of load | higher requests. Its container has `resizePolicy: RestartContainer` for memory |

**Expected:**

- From about minute 10, the first recommendation, to minute 20: the pods of
  `evicted` are left alone; `restarting` gets its CPU request in place,
  ~`330m`, keeps `64Mi` of memory and does not restart. Both are **Drifted**
  with `outside maintenance window` beside it, and the policy stays `Ready`.
- At minute 20 a reconcile starts as the window opens: the pods of `evicted`
  are replaced one at a time, on ~`110m`, and the container of `restarting`
  restarts once, with its memory request.

```bash
make test-scenario-maintenance-window WINDOW=5m
kubectl get pods -n scenario-maintenance-window \
  -o custom-columns=NAME:.metadata.name,CPU:.spec.containers[0].resources.requests.cpu,MEM:.spec.containers[0].resources.requests.memory,RESTARTS:.status.containerStatuses[0].restartCount,STARTED:.status.startTime
# what waits for the window
kubectl logs -n k8s-sustain deploy/k8s-sustain --since=5m | grep 'maintenance window'
```

### `single-replica`

1-replica Deployment, **no PodDisruptionBudget**, requesting `100m` CPU for
~`300m` of load. As in [`quota-reject`](#quota-reject), the pod is Burstable
and the policy sets every limit equal to its request, so the recommendation
cannot be resized in place on any Kubernetes version and the controller falls
back to eviction. That eviction would take the Deployment's last Ready pod,
and the policy leaves `update.eviction.lastReadyPod` at its default, `Keep`.

**Expected:**

- **No pod is evicted.** The pod keeps serving on its original `100m` request:
  same name, same start time.
- The workload is **Drifted** (1 stale pod of 1) and not Blocked: no Warning
  event, no `k8s_sustain_workload_retry_state` series.
- The controller logs the pod it kept at `info`, on every reconcile.

```bash
# the pod is never replaced and stays at 100m
kubectl get pods -n scenario-single-replica -l app=stress \
  -o custom-columns=NAME:.metadata.name,CPU:.spec.containers[0].resources.requests.cpu,STARTED:.status.startTime
# the rejected resize and the withheld eviction
kubectl logs -n k8s-sustain deploy/k8s-sustain --since=15m \
  | grep -E 'rejected as invalid|no Ready pod'
```

A rollout replaces the pod with no downtime and the webhook gives the
replacement the recommendation; or let the controller evict the pod, and
accept the downtime:

```bash
kubectl rollout restart -n scenario-single-replica deployment/stress
# or
kubectl patch policy scenario-single-replica --type merge \
  -p '{"spec":{"rightSizing":{"update":{"eviction":{"lastReadyPod":"Evict"}}}}}'
```

### `resize-deferred`

Requires k8s ≥ 1.33. 2-replica Deployment requesting `100m` CPU per pod for
~`700m` of load, on a node a pool of idle filler pods keeps full: the fillers
request `500m` each and more of them are asked for than the node fits, so the
node has less than `500m` free and the fillers left Pending take any CPU that
frees up. The fillers run at a negative priority. This scenario defers every
other scenario's request increases while it runs, so `make test-scenario-all`
leaves it out: apply it by name, on its own.

**Expected:**

- The controller resizes both pods in place to ~`770m`. The node has no room
  for the increase, so the kubelet reports each resize `Deferred`: the pods'
  specs show ~`770m` while they still run `100m`.
- Meanwhile the pods count stale and the workload is **Drifted**, although
  their specs match the recommendation.
- Once the resizes have been deferred for longer than
  `--resize-deferred-timeout` (`RESIZE_DEFERRED_TIMEOUT`, `1m` in the
  harness), the controller evicts one pod, the first by name. The scheduler
  preempts fillers for its replacement, which the webhook gives ~`770m`: more
  of them than that request alone needs, since it counts both stress pods at
  the ~`770m` their specs carry, not at the `100m` they run.
- The room the preempted fillers leave serves the second pod too: within
  seconds the kubelet enacts the resize it had deferred, and that pod runs
  ~`770m` without a restart. The controller waits for the replacement to be
  Ready, reads the second pod again, finds it running the recommendation and
  leaves it alone. Only a second pod whose resize is still `Deferred` after
  the wait is evicted in turn.
- So expect one eviction, not two. `kubectl get pods` shows one stress pod
  seconds old and one as old as the scenario, neither restarted; in the
  custom-columns command below both show `RUNS` equal to `SPEC` and no
  `VERDICT`. The controller logs one `evicting pod` line with
  `deferred for`, the fillers carry `Preempted` events, and the Deployment's
  `ResourcesUpdated` events tell the same: `Resized pods in place …` first,
  then one `Evicted pods …`. A later `Resized pods in place …` is the
  recommendation moving with the short window.
- Both pods end on ~`770m` and the workload is Safe.

```bash
# the node is full: cpu requests close to 100%
kubectl describe node | grep -A8 'Allocated resources'
# what each pod's spec asks, what it runs, the kubelet's verdict and since when
kubectl get pods -n scenario-resize-deferred -l app=stress \
  -o custom-columns='NAME:.metadata.name,SPEC:.spec.containers[0].resources.requests.cpu,RUNS:.status.containerStatuses[0].resources.requests.cpu,VERDICT:.status.conditions[?(@.type=="PodResizePending")].reason,SINCE:.status.conditions[?(@.type=="PodResizePending")].lastTransitionTime'
# the eviction past the deadline, and the fillers preempted for the replacement
kubectl logs -n k8s-sustain deploy/k8s-sustain --since=15m | grep 'deferred for'
kubectl get events -n scenario-resize-deferred --field-selector reason=Preempted
# the outcome: one new stress pod, one that kept its age, then what was applied
kubectl get pods -n scenario-resize-deferred -l app=stress
kubectl get events -n scenario-resize-deferred --field-selector reason=ResourcesUpdated
```

On a node with more than 32 CPUs, raise the filler Deployment's `replicas`
until some fillers stay Pending.

### `recommend-only`

Clone of `steady` — same `500m / 256Mi` requests, same ~`200m / ~100Mi`
load — but the Policy sets `spec.rightSizing.recommendOnly: true` (see the
[Policy reference](../reference/policy.md#specrightsizingrecommendonly)).
The update mode stays `deployment: Ongoing` on purpose: it is the
`recommendOnly` field, not the mode, that suppresses the apply. Run
`scenario-steady` alongside to watch a dry-run policy and an active one
coexist.

**Expected:**

- A `WorkloadRecommendation` is computed and cached with the same
  convergence target as `steady` (~`220m` / ~`128Mi`):

  ```bash
  kubectl get wlrec -n scenario-recommend-only deployment-stress -o yaml
  ```

- **The pod is never recycled**: same UID over time, requests stay
  `500m/256Mi` indefinitely — in `make test-scenario-status` the
  recommendation never converges with current and `RECYCLED` stays `no`:

  ```bash
  kubectl get pod -n scenario-recommend-only -l app=stress \
    -o jsonpath='{.items[0].metadata.uid}{" "}{.items[0].spec.containers[0].resources.requests}{"\n"}'
  ```

- **The webhook does not inject either**: delete the pod (only after the
  `WorkloadRecommendation` above exists — before that, the young-workload
  gate would also leave the replacement unmutated and the check proves
  nothing) and the replacement comes back with the template's `500m/256Mi`:

  ```bash
  kubectl delete pod -n scenario-recommend-only -l app=stress
  # wait for the replacement, then re-run the jsonpath above: still 500m/256Mi
  ```

- The operator says why nothing happens — the controller logs
  `recommend-only: applying nothing`, and the webhook logs
  `recommend-only: would inject resources` on pod creation, both with
  `source=policy`:

  ```bash
  kubectl logs -n k8s-sustain -l app.kubernetes.io/name=k8s-sustain --tail=500 \
    | grep 'recommend-only'
  ```

### `recurring`

A namespace-scoped CronJob (`launcher`, every 2 minutes) plays an external
scheduler like Airflow: each run creates a bare Pod
`etl-recurring-<timestamp>` (no `ownerReferences`) with the stable
`k8s.sustain.io/owner-name: etl-recurring` annotation, waits ~30s for it to
finish, then **deletes it**. That leaves ~80s of every 120s with no pod of the
identity at all — longer than the harness's 30s reconcile interval — so the
controller must keep the identity alive from its `WorkloadRecommendation`
alone. `recurring.yaml`'s header holds the measured chronologies.

**Expected:**

- `pod-etl-recurring` survives every gap and `status.observedAt` advances
  while no pod exists; `k8s_sustain_wlr_refresh_total` counts those refreshes.
- The first ~6 runs are admitted at the template's `500m / 256Mi` while the
  10-minute workload-age gate holds
  (`recommendation_skipped_total{reason="workload_too_young"}` climbs).
- After the gate each run counts for one CPU point, and a low one. A run is
  over within a minute, before the
  [CPU rate rule](../reference/recording-rules.md#k8s_sustaincontainer_cpu_usagerate1m)
  is evaluated again, so the rule reads it once, through `rate()` over the two
  samples it left: a third to two thirds of the ~`200m` it uses while it
  runs. At `WINDOW=10m` the CPU request moves between ~`75m` and ~`130m` from
  run to run, with realistic memory (~`62Mi`). At `WINDOW=2m` the window holds
  a single run and the request follows its one point (~`60m` to ~`95m`). Every
  run starts at the same second of the minute and reads low the same way, so
  a longer window does not raise it. See
  [Standalone Pods & Identity Grouping](standalone-pods-and-grouping.md).
- A run is counted only when kube-state-metrics is scraped while its pod
  exists: that scrape is how `k8s_sustain:pod_workload` learns which identity
  the pod reports into. The pod exists ~40s of every 120s and the bundled
  scrape interval is 1m. When the scrape falls in the gap between two runs, no
  run is mapped: the identity has no usage, `pod-etl-recurring` stays `NoData`
  with no `status.containers`, and every run is admitted at the template's
  `500m / 256Mi`. Which of the two an install gets depends on the second of
  the minute at which its Prometheus scrapes kube-state-metrics, and holds
  until Prometheus restarts.

```bash
kubectl get pods -n scenario-recurring -l app=etl-recurring
kubectl get wlrec -n scenario-recurring pod-etl-recurring \
  -o jsonpath='{.status.observedAt}{"\n"}'
kubectl get pod -n scenario-recurring -l app=etl-recurring \
  --sort-by=.metadata.creationTimestamp \
  -o jsonpath='{.items[-1].spec.containers[0].resources}{"\n"}'
```

### `namespace-optin`

Two Deployments in one namespace, same shape as `steady`, but neither
carries a `k8s.sustain.io/policy` annotation of its own anywhere: `web` opts
in purely through the Namespace's `k8s.sustain.io/policy` annotation, and
`opted-out` sets `k8s.sustain.io/opt-out: "true"` on its own
`metadata.annotations` to override that inherited opt-in. Validates the
delegated, most-specific-first annotation resolution (see the [Annotation
reference](../reference/annotation.md)).

**Expected:**

- `web`: CPU request drops from `500m` to ~`220m`, memory from `256Mi` to
  ~`128Mi`, within `WINDOW + reconcile_interval` — exactly like `steady`,
  despite carrying no annotation of its own anywhere.
- `opted-out`: requests stay pinned at `500m / 256Mi` forever; it is never
  reconciled.

  ```bash
  kubectl get deploy -n scenario-namespace-optin \
    -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.spec.template.spec.containers[0].resources.requests}{"\n"}{end}'
  ```

### `limitrange`

One Deployment in a namespace whose LimitRange caps a container at `200m` /
`512Mi`, allows a limit of at most twice its request, and defaults limits of
`200m` / `256Mi`. The container declares requests of `100m` / `128Mi` and no
limit, and keeps a whole core busy, throttled at its `200m` limit. The policy
sets `noLimit` on CPU and a memory limit of three times the request. The
container is [capped](../concepts/recommendation-pipeline.md#capped) at that
limit all along and nothing is raised for it: the Policy sets no CPU limit to
raise, and the one the namespace defaults is its `max`.

**Expected:**

- CPU request `200m`: usage plus headroom asks for ~`220m`, the LimitRange's
  `max` caps it.
- CPU limit `200m`: the namespace defaults a limit, so `noLimit` cannot remove
  it and the limit is the `max`.
- Memory request ~`180Mi`, memory limit twice that (~`360Mi`): the
  LimitRange's ratio, not the policy's `3`.
- The pod is resized or replaced with those values and admitted; the workload
  is never Blocked.

```bash
# limitRange stages: on the CPU request and limit (max: 200m), on the memory
# limit (ratio: "2")
kubectl get wlrec -n scenario-limitrange -o yaml

kubectl get pod -n scenario-limitrange -l app=stress \
  -o jsonpath='{.items[0].spec.containers[0].resources}{"\n"}'
```

## Observability

`make test-scenario-status` prints a table:

```text
NAMESPACE                    POD                    CPUreq    CPUrec    MEMreq    MEMrec    RECYCLED
scenario-overprovisioned     stress-xxxxx           300m      54m       512Mi     48Mi      yes
scenario-steady              stress-yyyyy           500m      217m      256Mi     128Mi     yes
```

The dashboard remains the richer source of truth — start a port-forward
and open `http://localhost:8090`:

```bash
kubectl port-forward -n k8s-sustain svc/k8s-sustain-dashboard 8090:8090
```

Every scenario appears in the table, including CronJob/Job runs (newest pod),
bare pods, and the `custom-name` override identity.

## Adding a new scenario

See [`hack/scenarios/README.md`](https://github.com/noony/k8s-sustain/blob/main/hack/scenarios/README.md).
