# Standalone Pods & Identity Grouping

The `k8s.sustain.io/owner-name` annotation lets a pod declare a logical
workload identity that overrides the one k8s-sustain would otherwise derive
from its `ownerReferences`. It covers two cases:

1. **Bare pods with no controller owner** — e.g. Airflow's
   `KubernetesPodOperator`, which by default launches a Pod directly with no
   parent Job.
2. **Grouping multiple owned workloads under one identity** — e.g. blue/green
   Deployments `app-blue` and `app-green` sharing one recommendation.

## How it works

Setting `k8s.sustain.io/owner-name: <value>` on a pod (directly, for bare
pods; or on a pod template, for owned workloads) is read in two places, both
from the annotation itself:

- The controller, the dashboard, the webhook and the OOM watcher group the
  pod under the override identity when they decide who governs it.
- kube-state-metrics exposes the annotation in `kube_pod_annotations`
  (`metricAnnotationsAllowList` in the chart's `values.yaml`), which a
  recording rule folds into `k8s_sustain:pod_workload`, so the pod's usage is
  aggregated under the same identity. Without the allowlist the override has
  no Prometheus data to query; see
  [Prerequisites](../getting-started/prerequisites.md#prometheus) when you
  bring your own Prometheus.

The value becomes the identity's `owner_name`, so it must be a valid label
value (RFC 1123, 63 characters or fewer). An invalid or empty value is treated
as absent by both readers: no override applies, and the pod is never
rejected. Since both read the annotation, a pod created while the webhook was
unreachable, or before k8s-sustain was installed, is grouped like any other.

## Bare pods (Airflow example)

A Policy opts bare pods in via `rightSizing.update.types.pod`:

```yaml
apiVersion: k8s.sustain.io/v1alpha1
kind: Policy
metadata:
  name: airflow-tasks
spec:
  selector:
    namespaces: ["airflow"]
  rightSizing:
    update:
      types:
        pod: OnCreate
```

Set both annotations on the Pod the task launches (via
`KubernetesPodOperator`'s `annotations` parameter):

```python
KubernetesPodOperator(
    ...
    annotations={
        "k8s.sustain.io/policy": "airflow-tasks",
        "k8s.sustain.io/owner-name": "etl-daily",
    },
)
```

Every run of this task — each a separate Pod with a random name suffix —
aggregates under the single identity `Pod/etl-daily` in the `airflow`
namespace, and the webhook injects resources at admission.

**Bare pods are never evicted, in any mode** — nothing would recreate them.
With `pod: Ongoing`, the controller resizes the identity's running pods in
place where the cluster supports it; otherwise the recommendation only reaches
the next pod through the webhook. `KubernetesPodOperator` creates
`restartPolicy: Never` pods, which have their own version requirement for
in-place resize — see [Version matrix](../concepts/in-place-updates.md#version-matrix)
and [Bare pods](../concepts/in-place-updates.md#bare-pods).

An in-place **memory** resize can restart the container, which for an Airflow
task means losing in-flight work. The
[downsize threshold](../concepts/update-modes.md#downsize-and-upsize-thresholds)
bounds how often a decrease triggers one; an increase is resized whatever its
size. If your tasks cannot tolerate a restart, use `pod: OnCreate`.

**Group membership.** A pod is a member of the identity when it has no
controller `ownerReference` and a valid `owner-name`. It is governed by the
policy it resolves to (pod or Namespace annotation — see
[Resolution order](../reference/annotation.md#resolution-order)) when that
policy manages `pod` and selects it, and only governed pods supply containers
and are resized. A ReplicaSet-owned pod carrying the same `owner-name` is
never a member of the `Pod` identity: it groups under its Deployment's kind.

**One owner-name, one policy.** When the pods of one `(namespace, owner-name)`
are governed by *different* policies, the identity is
[Conflicted](../concepts/workload-recommendations.md#conflicted-identities): no
policy governs it, nothing is recomputed or resized, and its recommendation is
frozen, still injected only into pods of the policy that last governed it. The
controller logs it on every reconcile of either policy:

```text
identity is Conflicted: its members opt into different Policies, so none
governs it and its recommendation stays frozen until they agree
```

Fix it by giving those pods their own `owner-name`, or by aligning their
`k8s.sustain.io/policy` annotation with the rest of the group. A pod that opts
out, or names a policy that does not exist or does not select it, is no party
to a conflict.

**Namespace scoping.** The grouping key is `namespace + owner-name`. The same
`owner-name` in two namespaces produces two separate identities; cross-namespace
grouping is not supported.

### Cold start and retention

A bare pod can start and finish between two reconciles. The first pod of a new
identity is admitted with its template resources and leaves a stub
`WorkloadRecommendation`, so the controller keeps recomputing the identity even
while no pod is running; later pods are injected once a recommendation exists.
A one-off pod that never returns does not converge, which is intended. See
[Cold start](../concepts/workload-recommendations.md#cold-start-stub-recommendations)
and [Retention for ephemeral workloads](../concepts/workload-recommendations.md#retention-for-ephemeral-workloads).

For recurring tasks, keep the Policy `window` long relative to the task's
period (the default `168h` is): a window of a few minutes holds a handful of
runs, and the recommendation moves with each of them.

A task that runs for less than a minute is seen through little data, whatever
the window:

- Its CPU is read once, and usually low. The
  [CPU rate rule](../reference/recording-rules.md#k8s_sustaincontainer_cpu_usagerate1m)
  reads a container gone within a minute through `rate()` over the few samples
  it left, which gives a third to two thirds of the rate it ran at. Only a run
  with a sample on each side of one of the rule's evaluations is read at its
  full rate. Tasks that start at varying seconds of the minute include such
  runs, and a high percentile over a long window finds them; tasks that always
  start at the same second may never have one.
- It is counted only when kube-state-metrics is scraped while its pod exists,
  which is how the recording rules learn which identity the pod reports into.
  A pod created and deleted between two scrapes contributes nothing, CPU or
  memory. When that is true of every run, the identity stays `NoData` and its
  pods keep their template resources.

The `recurring` scenario in [Local testing](local-testing.md#recurring) shows
both.

## Grouping owned workloads (blue/green example)

Set the same annotation on the pod template of each Deployment to group:

```yaml
spec:
  template:
    metadata:
      annotations:
        k8s.sustain.io/policy: my-policy
        k8s.sustain.io/owner-name: app
```

Both `app-blue` and `app-green` report into one `Deployment/app` identity — one
Prometheus aggregate and one `WorkloadRecommendation` (`deployment-app`).
The recommendation covers the **union** of the members' containers, so a
container only `app-green` declares is still sized. **Applying stays per real
Deployment**: each Deployment's own pods are resized or evicted independently,
against the shared recommendation narrowed to the containers that Deployment
declares. Where both declare a container, the newest Deployment's requests and
limits are the ones recorded. The identity is as old as its oldest member (or
its `WorkloadRecommendation`), so a fresh `app-green` does not reset the
[minimum age](../concepts/recommendation-pipeline.md#stages). Members opting
into different policies make the identity
[Conflicted](../concepts/workload-recommendations.md#conflicted-identities).
Health is reported for the identity, not per Deployment: pod and
stale-pod counts are summed over the members and the identity is Blocked when
any member is (see [Metrics](../reference/metrics.md#what-owner_kind-and-owner_name-name)),
so the dashboard row `Deployment/app` carries every member's state.

**Keep the members' autoscaler state consistent.** If one member has an
HPA/ScaledObject and another has none (or a different kind), a single member's
autoscaler shapes the shared recommendation for all of them, which can over- or
under-provision the others. The controller reports this with a `V(1)` log and
`k8s_sustain_group_autoscaler_mismatch_total`; fix it by attaching or removing
the autoscaler on the other members.

## Dashboard

`Pod` is a regular workload kind in the dashboard: it appears in the workload
list and facet filters, and the simulator accepts `ownerKind: Pod`,
`ownerName: <owner-name value>`. The dashboard reads identities from the same
inventory as the controller, so groups, their union containers, their age and
a Conflicted state show exactly as the controller treats them, and a group's
detail page lists the events of all its members.
