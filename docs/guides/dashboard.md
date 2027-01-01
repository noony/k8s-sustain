# Dashboard

k8s-sustain includes a built-in, read-only web dashboard for exploring policies, viewing workload resource usage, and simulating policy changes before applying them.

## Running the Dashboard

### Standalone (CLI)

```bash
k8s-sustain dashboard \
  --bind-address=:8090 \
  --prometheus-address=http://prometheus:9090
```

The dashboard is then available at `http://localhost:8090`.

At startup, the dashboard pings Prometheus and logs an error if it is unreachable; it still starts, and `/readyz` reports not-ready until Prometheus answers.

!!! note
    The dashboard requires access to:

    - A **Kubernetes cluster** (via kubeconfig or in-cluster config) to list policies and workloads
    - A **Prometheus server** with the k8s-sustain recording rules to query metrics

### CLI Flags

| Flag                      | Default                      | Description                              |
|---------------------------|------------------------------|------------------------------------------|
| `--bind-address`          | `:8090`                      | Address the dashboard server listens on  |
| `--log-level`             | `info`                       | Log level (debug, info, warn, error). The Helm chart sets `error`, which drops the startup and access logs. |
| `--cors-allowed-origins`  | `(empty — same-origin only)` | Allowed CORS origins (comma-separated). Use `*` to allow all (not recommended). |

The dashboard also reads the [global flags](../reference/cli.md#global-flags),
with the same environment variables as the controller and the webhook:
`--prometheus-address` (`K8SSUSTAIN_PROMETHEUS_ADDRESS`, default
`http://localhost:9090`), the Prometheus authentication and TLS flags
(`--prometheus-bearer-token-file`, `--prometheus-basic-auth-*`,
`--prometheus-headers`, `--prometheus-tls-*`; see the
[Authenticated Prometheus guide](authenticated-prometheus.md)), and
`--excluded-namespaces` (`K8SSUSTAIN_EXCLUDED_NAMESPACES`), so its views show
a workload in an excluded namespace governed by no Policy, exactly as the
controller and the webhook treat it.

When a request carries an `Origin` header and a CORS allowlist is configured,
the dashboard appends `Vary: Origin` to the response so shared caches never
serve one origin's `Access-Control-Allow-Origin` header to another.

### Helm Chart

The dashboard is enabled by default (`dashboard.enabled: true`). All `dashboard.*` values, including `corsAllowedOrigins`, `ingress.*` and `httpRoute.*`, are listed in the [Helm values reference](../reference/helm-values.md#dashboard). If Prometheus needs credentials, the top-level `prometheusAuth` block configures the dashboard and the controller alike.

Access it via port-forward (the Service is named `<fullname>-dashboard`, e.g. `k8s-sustain-dashboard` for a release called `k8s-sustain`):

```bash
kubectl port-forward svc/k8s-sustain-dashboard 8090:8090
```

!!! warning "Authenticate before exposing it"
    The dashboard has **no built-in authentication**. It listens on a `ClusterIP` Service, so it stays cluster-internal until you add an Ingress/Gateway. When you expose it beyond `kubectl port-forward`, never expose it directly — front it with an identity-aware proxy such as **Cloudflare Access**, `oauth2-proxy`, or an authenticating Ingress (OIDC/SSO, mTLS). See [Hardening options](../security.md#hardening-options).

## Using the Dashboard

Every navigation target — table rows, names, policy links, breadcrumbs, the Overview KPI cards and attention queue, **Open in Simulator** — behaves like a regular link: **Cmd/Ctrl-click** or **middle-click** opens it in a new tab, and right-clicking a name offers "Open in new tab".

### Risk state

Every row, badge, KPI and attention list shows one **Risk state** per workload identity (an owner-name group or bare-pod group is one identity), classified once by the backend in this precedence:

1. **Conflicted** — the identity's members opt into different Policies, so no Policy governs it and its recommendation is frozen (see [Conflicted identities](../concepts/workload-recommendations.md#conflicted-identities)).
2. **Blocked** — the controller's last attempt to apply the identity's recommendation to a member failed, transiently (retried with backoff) or permanently (retried every reconcile, e.g. missing RBAC), and none has succeeded since.
3. **At risk** — an OOM kill in the last 24 hours, counted once whether its container restarted after it or, with `restartPolicy: Never`, did not.
4. **Drifted** — pods whose running resources still differ from the recommendation beyond the policy's [thresholds](../concepts/update-modes.md#downsize-and-upsize-thresholds); a decrease the policy suppresses, a request increase too small to evict a pod for, or a change to limits alone that waits for the pods' replacements, is not drift. Running resources are what the kubelet enacted: a pod whose in-place resize of a request the kubelet has deferred or cannot enact is drifted although its spec shows the recommendation (see [Resizes the kubelet has not enacted](../concepts/in-place-updates.md#resizes-the-kubelet-has-not-enacted)). A workload whose last Ready pod the controller will not evict is drifted too, until that pod is resized in place or replaced (see [Eviction safeguards](../concepts/update-modes.md#eviction-safeguards)), and so is one whose namespace's quota [has no room](../concepts/update-modes.md#changes-the-quota-has-no-room-for) for the recommendation, or whose change waits for a [maintenance window](../concepts/update-modes.md#maintenance-windows).
5. **Safe** — none of the above.

An identity that is both Blocked and OOM-killed shows as Blocked, everywhere. Blocked, At risk and Drifted come from the controller's identity-keyed metrics and the [`k8s_sustain:workload_oom_24h`](../reference/recording-rules.md#k8s_sustainworkload_oom_24h) rule (see [Metrics](../reference/metrics.md#what-owner_kind-and-owner_name-name)), so an owner-name group shows its members' combined state under the group's name. Conflicted comes from the identity inventory the dashboard shares with the controller.

Every view counts the same identities: those of the inventory, so a signal left behind by a deleted workload counts nowhere. Each Risk-state count on the Overview equals the Workloads list filtered by that state.

### Time range and auto-refresh

Overview, Workload Detail, Policy Detail and Simulator share one **time range picker**.

- **Relative presets** — Past 5 Minutes, 15 Minutes, 30 Minutes, 1 Hour, 4 Hours, 1 Day, 2 Days, 1 Week, 1 Month. They re-anchor to "now" on every load and refresh.
- **Absolute range** — "Select from calendar…" opens a month calendar. Click a start and an end day (in either order; a single day selects that whole day), set the **From**/**To** times, and click **Apply**. Future days are disabled and an end in the future is clamped to now.
- **Timezone** — dates display in the browser's local timezone; API calls use UTC epoch seconds.
- **Shareable URLs** — the range is encoded as `from_ts`/`to_ts` (epoch seconds); relative presets also carry a `window` hint so the URL re-anchors to "now" on reload.
- **Auto-refresh** — every 60 seconds while the tab is visible, paused while it is hidden. Absolute ranges stay fixed.

Charts always span the full selected window: a workload with less history than the range shows its data at the right edge. **Drag horizontally** on a Workload Detail or Simulator chart to zoom; the zoom becomes the active absolute range (URL, picker and every chart update together) and a **Reset zoom** button returns to the previous range.

### Overview Page

The overview is a vertical flow of six bands:

1. **KPI strip** — seven cards:
    - **CPU saved** and **Memory saved** — absolute saving, share of cluster requests, and a 7-day sparkline.
    - **Conflicted**, **Blocked**, **At risk** and **Drifted** — how many identities are in each [Risk state](#risk-state), under what puts an identity there (`policies disagree`, `last apply failed`, `OOM in 24h`, `pods not on rec`); each identity counts once, under its state, and each count is its Needs attention total. Click one to open the Workloads list filtered to that state, which lists exactly that many.
    - **Coordinated** — identities whose stored recommendation was adjusted for an HPA or KEDA ScaledObject, according to its [trace](../concepts/recommendation-pipeline.md#trace) (see [Autoscaler coordination](../concepts/autoscaler-coordination.md)), counted across every identity.
2. **Savings** — CPU and memory side by side, each plotting three lines over the selected range:
    - **Usage** — measured CPU rate or memory working set, summed across containers in policy-managed workloads.
    - **Current request** — the request on running pods, post-injection.
    - **Original request** — the pod-template request before k8s-sustain rewrote it (`k8s_sustain_workload_template_*`).

    All three are scoped to managed workloads (usage and current-request queries are joined `and on(namespace, owner_kind, owner_name, container) k8s_sustain_workload_template_*`). The gap between *original* and *current request* is the realised saving; the gap between *current request* and *usage* is the remaining headroom.
3. **Cluster headroom** — a stacked bar for CPU and memory split into `used`, `idle` and `free`, from the `k8s_sustain:cluster_cpu_headroom_breakdown` and `..._memory_headroom_breakdown` recording rules.
4. **Needs attention** — four lists, one per non-Safe [Risk state](#risk-state) in precedence order, each identity in exactly one: **Conflicted** (with the policies its members opt into), **Blocked** (most retry attempts first), **At risk** (most OOM kills first) and **Drifted** (most stale pods first). Each header shows how many identities are in that state and collapses its list; each list shows the worst ten, links each row to the identity's detail page, and links to the filtered Workloads list for the rest.
5. **Policy effectiveness** — per-policy identity count, CPU/memory saved, and the number of Blocked identities it governs.
6. **Recent activity** — the latest reconcile and pod-recycle events from the controller.

### Workloads Page

Lists every workload identity (Deployments, StatefulSets, DaemonSets, Argo Rollouts, CronJobs, standalone Jobs, and bare Pods carrying `k8s.sustain.io/owner-name`) across the cluster, whether or not a policy governs it. Objects sharing an owner-name are one row, with the union of their containers. Jobs spawned by a CronJob are folded under their CronJob row.

The rows come from the same identity inventory the controller reconciles from (`internal/inventory`), so membership, containers, age, Departed and the governing Policy agree with what the controller does.

- **Stat strip** — Total, Automated (governed by a policy) and Manual counts, plus **Conflicted** when any identity is.
- **Filters** — namespace, kind, status (Automated / Manual), lifecycle (Live / Departed, default any), risk (Conflicted / Blocked / At risk / Drifted / Safe), autoscaler (Has / No autoscaler), and a name search. **Reset filters** clears them all and returns to page 1, keeping the sort order. Filters, sort order and page are kept in the URL query string (e.g. `/workloads?namespace=prod&risk=at-risk&sort=-stalePods`), so browser Back from a workload restores the list and a filtered view can be bookmarked or shared.
- **Columns** — Namespace, Kind, Name, **Risk**, **Drift** (stale/total pods, e.g. `2/5`, followed by why the controller withholds a change from some of them: `last Ready pod`, `no quota room`, `outside maintenance window`), **Policy** (links to the governing policy; a Conflicted identity names the policies its members opt into, in red) and container count. Sorted by name by default; click Namespace, Kind, Name, Drift or Policy to sort across all pages, click again to reverse.
- **Risk** — the identity's [Risk state](#risk-state): `Conflicted`, then `Blocked`, then `At risk`, then `Drifted`, otherwise `Safe`.
- **Name badges** — **Autoscaler** when an HPA or KEDA ScaledObject targets the workload; **Coordinated** when autoscaler coordination adjusted its stored recommendation, followed by the non-trivial factors (`×1.15 CPU`, `×1.10 mem` overhead, `· replica ×0.80`) read from the recommendation's [trace](../concepts/recommendation-pipeline.md#trace); **Departed · last seen X ago** for an identity with no live member.

Departed rows come from a retained `WorkloadRecommendation` whose identity has no live member left (completed bare pods, a deleted or finished standalone Job). They stay listed for the retention window (`--recommendation-retention`, default `168h`); see [Retention for ephemeral workloads](../concepts/workload-recommendations.md#retention-for-ephemeral-workloads).

### Workload Detail

- **Header** — kind, namespace, container count, **Automated** + policy link, **Conflicted** with the policies its members opt into, or **Manual**; **Departed** when no member is live; the [Risk state](#risk-state) badge, and the **Coordinated** badge with its factors when autoscaler coordination shaped the stored recommendation.
- **Status** — three cards: **Mode** (`OnCreate` / `Ongoing`), **Drift** (stale/total pods), **OOM 24h**.
- **Withheld changes** — shown only while the controller [withholds](../reference/metrics.md#k8s_sustain_workload_withheld_pods) a change from some pods: how many, and what they wait for.
- **Blocked** — a band shown only while a member of the identity is Blocked: the failed step (`prometheus`, `patch`, `resize` or `store`) and the attempt count across members.
- **Recommendation** — the Recommendation stored in the identity's `WorkloadRecommendation`, current vs. recommended CPU and memory request and limit per container (init containers flagged; `— removed —` where the limit is stripped), with the outcome of the controller's last pass (`Computed`, `No data`, `Too young`, `Fetch failed`, `Conflicted (frozen)`) and when it was last computed. **How this was computed** expands each container's stored [trace](../concepts/recommendation-pipeline.md#trace) into a table: CPU and memory after each stage that ran, request stages (usage percentile, OOM floor, the request raised for a capped limit, headroom, min/max clamp, autoscaler coordination, the fit to the largest node the pod can land on, the request within the LimitRange, the rounding to integer CPU, the request kept for lack of data) then limit stages (the limit strategy, the limit raised above the cap, the limit within the LimitRange, the guard that raised a limit below the request), each with its facts as recorded (`determined: true` when the OOM floor set the request, coordination's factors, `scaled` when a clamp capped the coordinated value). A stage the dashboard has no name for is shown under its own. A request marked **kept, no data since …** belongs to a resource the controller's last pass had [no data for](../concepts/workload-recommendations.md#a-resource-without-data): the request and limit shown are those of its last computation, kept since the time the mark gives, and its trace ends with **Kept for lack of data**. Nothing is recomputed here; use the Simulator for that. For a DaemonSet that holds variants, a note says this card is its **all-nodes Recommendation**: what a pod gets on a node whose size has no trusted variant.
- **By node size** — shown only for a DaemonSet whose `WorkloadRecommendation` holds [variants](#by-node-size), under the Recommendation card: one entry per node size, with its requests, limits and trace.
- **Charts** — per container, a CPU and a memory chart, each with [two usage lines](#two-usage-lines): the **replica average** (solid, filled) and the **busiest replica's percentile the recommender reads** (dashed, same colour). With them, the workload's **historical request** (amber dashed, stepped) and **limit** (amber dotted), plus the stored Recommendation's **request** (green long-dashed line) and **limit** (green dotted line; none where the limit is kept or removed). A DaemonSet's charts are over all its nodes: the usage of every pod, and its all-nodes Recommendation. The stored values are drawn flat: the detail page never recomputes a recommendation at past instants, the Simulator does. Without historical request data in Prometheus, the request line falls back to the current spec. Lines break across gaps longer than ~1.5× the query step (between CronJob runs, scaled to zero). Memory charts show **OOM kills** as red markers with a count: the kills the [`k8s_sustain:container_oom_kills`](../reference/recording-rules.md#k8s_sustaincontainer_oom_kills) rule recorded, the same ones At risk and the OOM floor count, read with the signal line's history and each at the end of its step they fell in. A workload no policy governs still has its markers: its history is read under the recommender defaults for them alone. Without kube-state-metrics, or when that history cannot be read, the markers are omitted.
- **Recent events** — k8s-sustain events about every member of the identity (the controller attributes each event to the member it acted on, so an owner-name group's or bare-pod group's events sit on several objects).
- **Open in Simulator** — jumps to the simulator with the workload pre-filled.

A **Departed** identity's detail page resolves from the retained `WorkloadRecommendation`, so the recommendation and the usage history for the time it ran remain visible.

#### By node size

A DaemonSet is [sized per node size](../concepts/recommendation-pipeline.md#variants): beside the Recommendation computed over all its nodes, its `WorkloadRecommendation` holds one variant per node size, and each pod gets the variant of its own node's size. The **By node size** table lists them, smallest size first:

| Column | Shows |
|---|---|
| **Node size** | The size, as `<cores>c-<GiB>Gi` (`8c-31Gi`), and since when the DaemonSet has had data for it. |
| **Nodes** | How many nodes of that size the cluster has now, cordoned and not Ready ones included; `–` when the dashboard could not read the nodes. `0` is a size with no node left, whose variant is kept for `--recommendation-retention` after its last node went. |
| **Container**, **CPU request**, **CPU limit**, **Memory request**, **Memory limit** | The variant's values, one row per container: what a pod on a node of that size is injected and resized with. `removed` is a limit the variant strips, `–` a value it does not hold. A container the variant does not list takes its all-nodes value, and so does a resource whose request and limit both show `–`. A request marked **kept, no data since …** is one the variant keeps from its last computation, as on the Recommendation card. |

Under each container, **How this was computed** expands the variant's own [trace](../concepts/recommendation-pipeline.md#trace), as on the Recommendation card. Its node fit is to the nodes of that size, not to the largest node the pod can land on.

A size marked **Not trusted yet** has no values of its own: pods on nodes of that size get the all-nodes Recommendation, the one the Recommendation card shows. **Not trusted yet** lasts 4 hours from the row's **First seen**, or the governing Policy's window when that is shorter: the longer of its CPU and memory windows, and never less than 10 minutes. With the default 168h windows that is 4 hours; a Policy whose longest window is `1h` trusts a size after 1 hour. An OOM kill on a node of that size ends the wait at once. A new node pool therefore starts on the all-nodes values and moves to its own up to 4 hours after its first samples, at the next reconcile. A size marked **Not trusted yet** without a **First seen** is one the DaemonSet has no data for now: the per-size recording rules hold no usable sample for its pods. Its wait starts when data returns, even if the size was trusted before.

The table is absent, and the page is as for any other workload, when the `WorkloadRecommendation` holds no variant: every kind but a DaemonSet, a DaemonSet under [`daemonSetSizing: AllNodes`](../reference/policy.md#specrightsizingdaemonsetsizing), and a DaemonSet whose Prometheus never had the [node-size series](../getting-started/prerequisites.md#prometheus). The workload list, the Risk state, **Drift** and **OOM 24h** stay per identity: Drift counts a pod against the variant of its own node's size, and an OOM kill on any size puts the DaemonSet At risk.

#### Two usage lines

Each chart draws two usage lines, because the recommender does not size a request from the average:

- **Usage (replica average)** — the container's CPU rate or memory working set averaged over the identity's running replicas, at each chart step: what a typical pod used then.
- **Busiest replica, p95 over 168h: what the recommender reads** — at each instant, what the usage signal read as of it: the percentile, over the window, of the busiest replica's usage, with the percentile and window of the identity's governing policy, which the label names. It is read through the same query the controller and the Simulator's [history](../concepts/recommendation-pipeline.md#history) run, and it is the request before the surge, headroom, the OOM floor, the min/max clamp and autoscaler coordination shape it. A stored request well above the line after a rise is the [surge](../concepts/recommendation-pipeline.md#surge), which the chart does not draw and the trace names. Plotting it recomputes nothing: the recommended request and limit drawn are still the stored ones.

The signal line sits above the average for three reasons: it follows the busiest replica, so load spread unevenly across replicas lifts it; it is a high percentile, so it tracks the top of the usage rather than its middle; and it covers a trailing window (a week by default), so it rises with a spike and stays up for a whole window after it, while the average falls back at once. One replica under a steady load shows the two close. Like the Simulator's history, the signal line holds at most about 300 points: the server coarsens its step to fit the range.

A chart without a signal line says why in a short note at its top:

- **No policy governs the workload** (Manual or Conflicted): there are no settings to read the signal under.
- **The policy keeps the request** of that resource (`keepRequest`): no signal sizes it.
- **The policy excludes init containers**: an init container is not sized.
- **Signal history unavailable**, with the reason, when the history cannot be read (Prometheus timed out, or the range loads more samples than `--query.max-samples`). The OOM markers, read with it, are missing too; the average and the rest of the page still show.

### Policies Page

A stat strip shows **Total policies**, **Workloads covered**, **Cluster CPU saved** and **Cluster Mem saved**. The table lists each policy's Name, **Status** (Ready condition), **Mode** (the update mode of each kind it manages), **Workloads**, **CPU saved**, **Mem saved**, **Blocked** (Blocked identities) and **Last applied**. Click a row for the policy detail page.

### Policy Detail

- **Stat strip** — Status, Matched Workloads (every identity the policy governs, Departed ones included, unaffected by the table filters), CPU saved, Memory saved.
- **Configuration** — per resource: window, percentile, surge hold (`Off` when the Policy sets `"0"`), headroom, min, max, keep request, limits strategy, and what a [capped](../concepts/recommendation-pipeline.md#capped) container gets (`Raise the limit` or `Ignore`). Below: the update mode of each kind the policy manages, `(in place)` marking `Ongoing` on a kind whose pods are only ever resized in place (CronJob, Job, Pod), ignore safe-to-evict annotations, whether the last Ready pod of a workload may be evicted, what the policy's [maintenance windows](../concepts/update-modes.md#maintenance-windows) allow on running pods now and when that changes (`at any time` without windows), on the clock of their time zone, exclude init containers, whether requests are fitted to the largest node the pod can land on, whether DaemonSets are sized per node size or over all nodes, whether integer CPU is kept, and autoscaler coordination (with `replicaBudgetAnchor` when set). **View as YAML** opens the Policy spec in a modal.
- **Selector** — target namespaces (or "all namespaces"), `matchLabels` and `matchExpressions`.
- **Effectiveness over time** — CPU and memory savings for this policy over the selected range.
- **Matched Workloads** — the identities the policy governs: Namespace, Kind, Name (with Departed badge), Risk, Drift, containers and their current CPU/memory requests; namespace filter, name search, **Reset filters**, and pagination (50 per page). Sorted by name by default; click Namespace, Kind, Name or Drift to sort across all pages. Filters, sort and page live in the URL alongside the time range, so Back from a workload restores the list.
- **Simulate All** — runs a [Simulation](#policy-simulator) with no override of every live identity the policy governs (`GET /api/policies/{name}/batch-simulate`) and shows a **Batch Simulation Results** card: aggregate CPU and memory savings (current → recommended) and a per-container table. "Current" is the request the container runs with; a container without one shows its recommendation but stays out of the totals. An identity whose outcome is **Too young** shows its numbers flagged as such and is left out of the totals, since the controller would not apply them; a **No data** one has none. A workload that fails to compute shows its error on its own row. A DaemonSet is one row at its all-nodes Recommendation, the value the [savings rules](../reference/recording-rules.md#k8s_sustaincluster_cpu_savings_cores) count: the batch computes no variant per node size, the Simulator does.

### Policy Simulator

A Simulation is the Recommendation the controller would compute for an identity, under what-if changes to its Policy's settings. With no change it is exactly the controller's: the same identity (members, containers, age), the same Policy settings, the same autoscaler, read for each member the Policy governs, the same node capacity, which each reads from the cluster at most once a minute, and the same LimitRanges of the identity's namespace — the one difference is that the dashboard has no live OOM watcher, so a kill the controller saw in the last 30 minutes but Prometheus does not hold yet raises the controller's memory floor and not the Simulation's.

1. Select a **workload** (namespace, kind, name). The kinds offered are those a Policy can manage (`GET /api/kinds`). **Open in Simulator** on a workload page fills it in.
2. The Simulation **starts from** the workload's governing policy, and every control shows that policy's settings with the recommender's defaults filled in (`168h` window, 95th percentile, no headroom, the existing limit kept, raised to the request when below it). Start from another policy instead with the **Start from** selector, which drops your changes; when no policy governs the workload, the defaults apply. **Reset** drops every change.
3. Change any of, per resource:
    - Window — the recommendation lookback (e.g. `168h`), independent of the chart time range
    - **Keep the current request** (`keepRequest`), or the percentile (50–100), headroom (0–100%) and min/max allowed it computes from. The [surge](../concepts/recommendation-pipeline.md#surge) has no control: a Simulation reads it over the starting policy's `surgeHold`
    - **Limits strategy** — `keepLimit`, `noLimit`, `equalsToRequest`, `requestsLimitsRatio` (with a multiplier), or `keepLimitRequestRatio`. Mirrors `spec.rightSizing.resourcesConfigs.<resource>.limits`.

    and for the workload: **autoscaler coordination** (with its replica budget anchor), **exclude init containers**, **fit requests to the largest node the pod can land on** (`nodeFit`), which shows what the Policy would recommend without the [node fit](../concepts/recommendation-pipeline.md#node-fit), and **keep integer CPU** (`keepIntegerCPU`), which needs the CPU limits strategy `equalsToRequest` or `keepLimitRequestRatio` — see [Integer CPU](../concepts/recommendation-pipeline.md#integer-cpu).

Only what you change is sent; everything else stays the starting policy's. The simulation re-runs automatically (debounced). The server checks the result against the Policy CRD's rules (ranges, minAllowed ≤ maxAllowed, at most one limit strategy, `keepRequest` alone, …) and shows a change it rejects above the form, keeping the last results; a rule the starting policy itself already breaks (admitted before the CRD gained it) is left to it. Results show:

- A **Savings impact** band — projected CPU and memory change, with a note when the outcome is **Too young** (the controller would not apply it yet).
- Per container: CPU/memory request and limit, current vs. recommended (`— removed —` under `noLimit`), and **How this was computed**: the Simulation's own [trace](../concepts/recommendation-pipeline.md#trace). A note above them names the window of live OOM kills the Simulation cannot see, as the server sends it.
- **By node size**, for a DaemonSet sized per node size: the [table](#by-node-size) of the detail page, with the variants the Simulation computes, from the same assembly as the controller's, one per node size the DaemonSet has data for. The per-container values above them are then its all-nodes values, which the savings band and the charts are about. A size is trusted from the `since` its stored variant holds, after the [wait](#by-node-size) the settings the Simulation runs with ask: an override that shortens both windows under 4 hours shortens it. A size the `WorkloadRecommendation` does not hold yet is first seen now and so shown **Not trusted yet**, as is one the computation has nothing to recommend for. Unlike the controller, which creates a variant only for a size the cluster has a node of and drops it after the retention window, the Simulation lists every size its window still holds samples of, the ones with `0` nodes included. Setting `daemonSetSizing` to `AllNodes` in the override removes the table.
- **Usage over time** — per container, one CPU and one memory chart of the Simulation's [history](../concepts/recommendation-pipeline.md#history): at each instant of the chart range, the **recommended request** (green long-dashed) and **recommended limit** (green dotted, no line where the container would run without a limit) the full computation gives from what every signal read as of that instant, the OOM floor as it stood then included. Under them, the usage the signal read (the **usage percentile of the busiest replica** over the policy's window; the recommended request stands above it for the hold after a rise, which is the surge), the **request** and **limit** the pods ran with (amber; the current spec when Prometheus has no history of them) and, on memory charts, the **OOM kills** as red markers. Each chart's note says that every point is computed as of its instant; autoscaler coordination has no history, so every instant is coordinated with today's HPA or ScaledObject, and a coordinated Simulation's charts say so too. Node capacity has none either: every instant is fitted to today's largest node, which a fitted Simulation's charts also say. Nor have the namespace's LimitRanges: every instant is bound by today's. The containers' own limits, which `keepLimit` and `keepLimitRequestRatio` derive from, are also today's. A chart holds at most about 300 points: the server coarsens the step to fit the range, and the step the picker asks for is only the finest it gets. When the history cannot be read (Prometheus timed out, or the range loads more samples than `--query.max-samples`), the numbers above still show, and the charts give way to **History unavailable** with the reason.

The simulator, the batch simulation and the controller build each identity's computation in one place (`recommender.Assemble`) and run one algorithm (`internal/recommender`): percentile over the busiest replica, the level it held, OOM-aware memory floor, limits derived from the real containers, and **autoscaler coordination** when an HPA or KEDA ScaledObject targets one of the identity's members. A Simulation is the only place the dashboard computes a recommendation; what is applied is what the controller stored. It dates the identity as the controller does (its earliest member or its `WorkloadRecommendation`, whichever is older) and reports a Too young identity's numbers with its outcome instead of hiding them.

When a container OOM'd in the last 24h, its simulated memory recommendation is floored at `max(kernel high-water peak, OOM-time cgroup limit × 1.20)`, exactly as the controller applies it (see [Recommendation pipeline](../concepts/recommendation-pipeline.md)). Sibling containers that did not OOM keep their plain percentile.

#### `POST /api/simulate`

```json
{
  "namespace": "prod", "ownerKind": "Deployment", "ownerName": "web",
  "window": "168h", "step": "10m",
  "policy": "other-policy",
  "override": {
    "resourcesConfigs": {
      "cpu": {"requests": {"percentile": 90}},
      "memory": {"requests": {"minAllowed": null},
                 "limits": {"keepLimit": false, "noLimit": true}}
    },
    "autoscalerCoordination": {"enabled": false}
  }
}
```

`window`/`step` (or `fromTs`/`toTs`) shape the charts only. `policy` names the Policy to start from; omitted, the identity's governing Policy. `override` is a [JSON merge patch](https://datatracker.ietf.org/doc/html/rfc7386) of `resourcesConfigs`, `autoscalerCoordination`, `excludeInitContainers`, `nodeFit`, `daemonSetSizing` and `keepIntegerCPU` onto that Policy's: a key replaces the Policy's, `null` removes it, and a limit strategy is changed by setting the old one to `false`. An override the Policy CRD would reject is a `400` whose `field` names the setting (e.g. `resourcesConfigs.memory.requests`); an unknown `policy` is a `404`. The response carries the `policy` it started from, the `effective` settings it ran with (override merged, every default explicit), the `outcome` (`Computed`, `TooYoung` or `NoData`), and per container the values and their `trace`. For a DaemonSet sized per node size, `variants` lists, smallest node size first, each size's `nodeSize`, `nodes` (absent when the nodes could not be read), `since`, whether it is `trusted`, and when it is its `containers` and `trace`; those top-level values are then the all-nodes ones, and `variants` is absent for every other identity. `history` holds the chart series, over all nodes: `stepSeconds`, the step the server chose for the range; per container and resource `usage`, `recommendedRequest`, `recommendedLimit`, `runningRequest` and `runningLimit`, each a list of `{timestamp, value}` in cores or bytes with no point where it has no value; and `oomKills`. A history that cannot be read leaves `history` out and says why in `historyError`; the response is still a `200`. `liveOOMWindowSeconds` is how long a kill the controller's OOM watcher saw counts as recent (`recommender.LiveOOMWindow`): a kill that recent and not yet in Prometheus raises the controller's memory floor and not the Simulation's.

## Troubleshooting

### "No metrics data available"

This message appears when Prometheus returns no time-series data for the workload. Common causes:

- **Recording rules not loaded** — k8s-sustain requires recording rules (`k8s_sustain:pod_workload`, `k8s_sustain:container_cpu_usage_by_workload:rate1m`, etc.). Verify they exist by querying `k8s_sustain:pod_workload` in Prometheus. The bundled Prometheus subchart embeds them. With an external Prometheus Operator, set `prometheusRule.enabled=true` to deploy them as a `PrometheusRule`. See [Recording rules](../reference/recording-rules.md).
- **Duplicate kube-state-metrics instances** — the recording rules deduplicate with `max by()`, but a hand-written query joining raw kube-state-metrics series can still fail with "many-to-many matching not allowed". Remove the duplicate kube-state-metrics or deduplicate the same way.
- **Dashboard querying Prometheus unauthenticated** — if the controller produces recommendations but every dashboard panel is empty, the dashboard is probably missing its Prometheus credentials. The chart wires both from the same `prometheusAuth` block, so this shows up when credentials were set by hand on the controller's Deployment only (see [Environment variables](authenticated-prometheus.md#environment-variables)).
- **Missing upstream metrics** — the recording rules depend on `kube_pod_owner`, `kube_replicaset_owner`, `container_cpu_usage_seconds_total`, `container_memory_working_set_bytes`, and `kube_pod_container_resource_requests` (for historical request lines). Ensure kube-state-metrics and cAdvisor metrics are scraped.

## HTTP API

The dashboard backs every UI page with a small JSON API under `/api/`. The same endpoints are useful for ad-hoc scripts and integrations.

### Routes

| Method | Path | Returns |
|---|---|---|
| `GET` | `/api/policies` | Policies with per-policy rollups (`workloadCount`, savings, `blockedCount`) |
| `GET` | `/api/policies/{name}` | One Policy. `maintenance`, present when it sets maintenance windows, says what they allow now (`allowed`: `Everything`, `ResizeInPlace`, `IncreaseInPlace` or `Nothing`), when that changes (`changesAt`) and to what (`changesTo`), the `timeZone`, and an `error` when they cannot be read |
| `GET` | `/api/policies/{name}/workloads` | Identities the policy governs, Departed ones included, Conflicted ones never (`namespace`, `search`, `page`, `pageSize`); `sort` = `name` (default), `namespace`, `kind` or `stalePods`, prefix `-` for descending. `total` counts rows after filters, `matched` before |
| `GET` | `/api/policies/{name}/batch-simulate` | A Simulation of every live identity the policy governs, each with its `outcome`, and the savings of the `Computed` ones against the requests their containers run with; a DaemonSet at its all-nodes value |
| `GET` | `/api/workloads` | Every identity in the cluster (filters: `namespace`, `kind`, `automated`, `departed`, `risk`, `autoscaler`, `search`, `page`, `pageSize`); `sort` = `name` (default), `namespace`, `kind`, `stalePods` or `policyName`, prefix `-` for descending. Each row carries `departed`, `policyName`, and `conflictingPolicies` for a Conflicted identity, and `withheld` (pods per reason) when a change is withheld; `counts` adds `conflicted` |
| `GET` | `/api/workloads/{namespace}/{kind}/{name}` | Identity detail: governing policy (or `conflictingPolicies`), `departed`, mode, `riskState`, drift, `withheld` (pods per reason), OOM 24h, blocked, coordination, events of every member, and the stored `recommendation` (`outcome`, `observedAt`, per-container values, per-container `trace`, `retained` naming per container the resources kept for lack of data with the time each was first kept, and for a DaemonSet that holds them its `variants` per node size, shaped as a [Simulation](#post-apisimulate)'s). Coordination factors come from the trace. `404` for an unknown identity |
| `GET` | `/api/workloads/{namespace}/{kind}/{name}/metrics` | Usage, request, limit and OOM time-series |
| `POST` | `/api/simulate` | A [Simulation](#post-apisimulate) of one identity: its governing (or a chosen) Policy with a what-if `override` |
| `GET` | `/api/kinds` | The workload kinds a Policy can manage, in the controller's order: each one's `name`, the `spec.rightSizing.update.types` field that manages it (`updateField`), and whether its pods are never evicted (`inPlaceOnly`) |
| `GET` | `/api/summary` | Overview snapshot: savings KPIs and `coordinatedCount`; headroom; `attention` keyed by Risk state (`conflicted`, `blocked`, `at-risk`, `drifted`), each `{total, rows}` with the worst ten rows, where `total` counts the same identities as `/api/workloads` filtered by that state; policy rollups |
| `GET` | `/api/summary/trend` | Overview savings time-series |
| `GET` | `/api/summary/activity` | Recent controller events |
| `GET` | `/healthz` | Liveness: always `200` |
| `GET` | `/readyz` | Readiness: pings Prometheus; `503` with the error when unreachable |
| `GET` | `/metrics` | Prometheus metrics: `k8s_sustain_dashboard_request_duration_seconds`, `k8s_sustain_dashboard_panic_total` |

Any other path serves the SPA.

### Response envelope

Every successful response is wrapped:

```json
{
  "data": { "...": "endpoint-specific payload" },
  "meta": { "requestId": "a1b2c3d4e5f60718293a4b5c" }
}
```

Errors use a parallel shape:

```json
{
  "error": {
    "code": "BAD_REQUEST",
    "message": "invalid pageSize \"-1\": must be 1..200",
    "field": "pageSize",
    "requestId": "a1b2c3d4e5f60718293a4b5c"
  }
}
```

Error `code` values are stable: `BAD_REQUEST`, `NOT_FOUND`, `METHOD_NOT_ALLOWED`, `SERVICE_UNAVAILABLE`, `INTERNAL`. The `field` key is only present on 400 responses that can be attributed to a single request input (page, pageSize, kind, risk, autoscaler, automated, window, step, limit, …).

### Request correlation

Every request gets an `X-Request-Id` header on the response, generated server-side when the client doesn't supply one. The same value is included in `meta.requestId` (success) or `error.requestId` (failure) and emitted into structured logs, so an operator can grep a single request across UI report, backend logs, and Prometheus telemetry.

Clients may forward their own value by sending `X-Request-Id: <id>` on the request — the dashboard echoes it back instead of generating a new one.

### Compression

Responses are gzip-encoded when the request advertises `Accept-Encoding: gzip` (browsers do this automatically; `curl --compressed` opts in). Large endpoints (`/api/workloads/.../metrics`, `/api/summary/trend`, `/api/policies/{name}/batch-simulate`) typically compress 5–10×.

Responses that must not carry a body (`204`, `304`, `1xx`), responses the handler declares empty with `Content-Length: 0`, and already-compressed content types (images, video, audio, archives) bypass compression entirely rather than being advertised as gzip. A response that *is* committed as gzip always carries valid gzip framing even when its body is empty (`GET /healthz`), so a gzip-aware prober never sees a zero-byte payload labelled `Content-Encoding: gzip`.

### Caching

`/api/summary` is the one cached endpoint: its cluster-wide snapshot is held in an in-memory LRU with a 60s TTL, and a successful response carries `Cache-Control: public, max-age=60`. Error responses drop that header so a single failed recompute is never re-served from a browser or proxy cache. Everything else is computed per request.

Three behaviours matter when the cache misses:

- **One recompute at a time.** The snapshot costs ~19 Prometheus queries, so concurrent misses (a dashboard open in several tabs, or a TTL that just lapsed under load) are collapsed onto a single shared computation instead of each firing its own fan-out. Each request still honours its own context deadline: a caller that gives up does not abort the shared work for the others, and a slow computation cannot make a fast one wait indefinitely.
- **A partial Prometheus failure never poisons the cache.** Only a fully successful recompute is stored. When some queries fail, the dashboard prefers the most recent complete snapshot for up to 10 minutes (10x the TTL) so a brief blip is invisible; past that it serves the fresh-but-partial result rather than pretending an arbitrarily old snapshot is current.
- **A cancelled request** that was waiting on a recompute falls back to that same recent snapshot when one exists, and otherwise returns `503 Service Unavailable` instead of an all-zeroes `200`.

### Routing and methods

Routes use Go 1.22 method-specific patterns, so the wrong HTTP verb returns `405 Method Not Allowed` with an `Allow` header listing the supported method(s). Path parameters (`{name}`, `{namespace}`, `{kind}`) are URL-decoded by the standard library.

An `/api/*` path that matches no registered route returns the JSON 404 error envelope (it is never rewritten to the SPA's `index.html`). Endpoints that fetch a single Kubernetes object return 404 only when the object is actually missing; any other API-server failure surfaces as a 500. `/api/summary/trend` returns `503 Service Unavailable` when every Prometheus query fails (a full outage), while partial failures still return the series that succeeded.

### Validation

Query parameters are validated strictly. Unknown enum values (`?risk=foo`, `?autoscaler=maybe`, `?kind=ReplicaSet`, `?sort=containers`) return 400 with the `field` set, instead of silently filtering out every workload. Likewise out-of-range integers (`?page=-1`, `?limit=10000`) and malformed durations (`?window=junk`) get a 400 pointing at the offending input.
