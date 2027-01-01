<script setup lang="ts">
import { ref, computed, onMounted, watch } from 'vue'
import { useRowLink } from '../composables/useRowLink'
import { workloadPath } from '../lib/routes'
import { api, type PolicySpec, type PolicyWorkloadsData, type BatchSimulateData } from '../lib/api'
import { useAutoRefresh } from '../composables/useAutoRefresh'
import { useTimeRange } from '../composables/useTimeRange'
import { useListQuery } from '../composables/useListQuery'
import { formatBytes, timeAgo } from '../lib/format'
import { outcomeLabel } from '../lib/outcomes'
import { limitsLabel } from '../lib/limits'
import { maintenanceLabel } from '../lib/maintenance'
import { getKinds, updateModes, type WorkloadKind } from '../lib/kinds'
import { rangeQueryParams, resolveRange } from '../lib/timerange'
import StatusBadge from '../components/StatusBadge.vue'
import ResourceDiff from '../components/ResourceDiff.vue'
import RiskBadge from '../components/RiskBadge.vue'
import WithheldMark from '../components/WithheldMark.vue'
import TrendChart from '../components/TrendChart.vue'
import TimeRangePicker from '../components/TimeRangePicker.vue'
import YamlPreviewModal from '../components/YamlPreviewModal.vue'
import PageHeader from '../components/PageHeader.vue'
import LoadingState from '../components/LoadingState.vue'
import ErrorState from '../components/ErrorState.vue'
import EmptyState from '../components/EmptyState.vue'
import Combobox from '../components/Combobox.vue'

const props = defineProps<{ name: string }>()
const { openRow } = useRowLink()
const loading = ref(true)
const error = ref('')
const policy = ref<PolicySpec | null>(null)
const workloadData = ref<PolicyWorkloadsData | null>(null)
const kinds = ref<WorkloadKind[] | null>(null)
const batchLoading = ref(false)
const batchData = ref<BatchSimulateData | null>(null)
const batchError = ref('')
const { range } = useTimeRange()
const yamlOpen = ref(false)
// Re-resolved whenever the policy reloads so a relative window's "now" matches
// the fetch that produced the points.
const trendWindow = computed(() => {
  void policy.value
  return resolveRange(range.value, Date.now())
})

const {
  filterRef,
  page,
  sort,
  sortArrow,
  searchInput,
  onSearch,
  hasFilters,
  clearFilters,
  apiQuery,
  onQueryChange,
  totalPagesOf,
  clampPage,
} = useListQuery({ filterKeys: ['namespace', 'search'], defaultSort: 'name' })
const nsFilter = filterRef('namespace')

function fetchPolicy() {
  const p = new URLSearchParams(rangeQueryParams(range.value, Date.now()))
  return api<PolicySpec>(`/api/policies/${props.name}?${p.toString()}`)
}

let workloadsRequest = 0
async function fetchWorkloads() {
  const id = ++workloadsRequest
  const w = await api<PolicyWorkloadsData>(
    `/api/policies/${props.name}/workloads?${apiQuery.value}`,
  )
  return id === workloadsRequest ? w : null
}

async function track(work: Promise<unknown>) {
  try {
    await work
    error.value = ''
  } catch (e: any) {
    error.value = e.message
  } finally {
    loading.value = false
  }
}

async function loadWorkloads() {
  const w = await fetchWorkloads()
  if (w) workloadData.value = w
}

function load() {
  // Without the kinds the page still renders, naming each by its raw key.
  return track(
    Promise.all([fetchPolicy(), fetchWorkloads(), getKinds().catch(() => null)]).then(
      ([pol, w, served]) => {
        policy.value = pol
        kinds.value = served
        if (w) workloadData.value = w
      },
    ),
  )
}

useAutoRefresh(() => {
  if (range.value.kind === 'relative') load()
})

onMounted(load)
watch(range, () => track(fetchPolicy().then((pol) => (policy.value = pol))))
onQueryChange(() => track(loadWorkloads()))
watch(() => workloadData.value, clampPage)

function rs() {
  return policy.value?.spec?.rightSizing?.resourcesConfigs || {}
}

function surgeHoldLabel(hold: string | undefined): string {
  return hold === '0' ? 'Off' : hold || '24h'
}

function whenCappedLabel(when: string | undefined): string {
  return when === 'Ignore' ? 'Ignore' : 'Raise the limit'
}

function selector() {
  return policy.value?.spec?.selector || {}
}

function autoscalerCoord() {
  return policy.value?.spec?.rightSizing?.autoscalerCoordination || {}
}

function eviction() {
  return policy.value?.spec?.rightSizing?.update?.eviction || {}
}

function excludeInit(): boolean {
  return policy.value?.spec?.rightSizing?.excludeInitContainers === true
}

function fitsLargestNode(): boolean {
  return policy.value?.spec?.rightSizing?.nodeFit !== 'Disabled'
}

function sizesDaemonSetsPerNodeSize(): boolean {
  return policy.value?.spec?.rightSizing?.daemonSetSizing !== 'AllNodes'
}

function keepsIntegerCPU(): boolean {
  return policy.value?.spec?.rightSizing?.keepIntegerCPU === true
}

function updateTypes() {
  return policy.value?.spec?.rightSizing?.update?.types || policy.value?.update
}

function matchExprs(): string[] {
  const ls = selector().labelSelector
  if (!ls?.matchExpressions) return []
  return ls.matchExpressions.map(
    (e) => `${e.key} ${e.operator}${e.values?.length ? ' [' + e.values.join(',') + ']' : ''}`,
  )
}

function sortedWorkloads() {
  return workloadData.value?.items || []
}

function totalPages() {
  return totalPagesOf(workloadData.value)
}

async function runBatchSimulate() {
  batchLoading.value = true
  batchError.value = ''
  try {
    batchData.value = await api<BatchSimulateData>(`/api/policies/${props.name}/batch-simulate`)
  } catch (e: any) {
    batchError.value = e.message
  } finally {
    batchLoading.value = false
  }
}

function savingsClass(millis: number): string {
  return millis > 0 ? 'savings-positive' : millis < 0 ? 'savings-negative' : ''
}

function cpuEffectivenessSeries() {
  const cpu = policy.value?.effectivenessSeries?.cpu || []
  if (cpu.length === 0) return []
  return [{ label: 'CPU saved', color: 'cpu', points: cpu }]
}

function memEffectivenessSeries() {
  const mem = policy.value?.effectivenessSeries?.memory || []
  if (mem.length === 0) return []
  return [{ label: 'Mem saved', color: 'mem', points: mem }]
}

function renderYaml(p: typeof policy.value): string {
  if (!p) return ''
  return `# k8s.sustain.io/v1alpha1 Policy ${props.name}\n` + JSON.stringify(p.spec || {}, null, 2)
}
</script>

<template>
  <LoadingState v-if="loading" variant="kpi" message="Loading policy…" />
  <ErrorState v-else-if="error" :message="error" @retry="load" />
  <template v-else-if="policy && workloadData">
    <div class="breadcrumb">
      <RouterLink to="/policies">Policies</RouterLink><span>/</span><span>{{ name }}</span>
    </div>

    <PageHeader :title="name" subtitle="Policy configuration and matched workloads">
      <template #actions>
        <TimeRangePicker v-model="range" />
      </template>
    </PageHeader>

    <div class="stats-row">
      <div class="stat-card">
        <div class="stat-label">Status</div>
        <div class="stat-value"><StatusBadge :conditions="policy.conditions" /></div>
      </div>
      <div class="stat-card">
        <div class="stat-label">Matched Workloads</div>
        <div class="stat-value">{{ workloadData.matched ?? workloadData.total }}</div>
      </div>
      <div class="stat-card">
        <div class="stat-label">CPU saved</div>
        <div class="stat-value text-success">{{ (policy.cpuSavingsCores || 0).toFixed(2) }}c</div>
      </div>
      <div class="stat-card">
        <div class="stat-label">Memory saved</div>
        <div class="stat-value text-success">
          {{ formatBytes(policy.memSavingsBytes || 0) }}
        </div>
      </div>
    </div>

    <div class="card">
      <div class="card-header">
        <h2>Configuration</h2>
        <button class="btn btn-secondary" @click="yamlOpen = true">View as YAML</button>
      </div>
      <div class="sim-grid">
        <div>
          <div class="section-label">CPU</div>
          <div class="rec-card">
            <div class="rec-row">
              <span class="label">Window</span
              ><span class="value">{{ rs().cpu?.window || '168h' }}</span>
            </div>
            <div class="rec-row">
              <span class="label">Percentile</span
              ><span class="value">{{ rs().cpu?.requests?.percentile || 95 }}%</span>
            </div>
            <div class="rec-row">
              <span class="label">Surge hold</span
              ><span class="value">{{ surgeHoldLabel(rs().cpu?.requests?.surgeHold) }}</span>
            </div>
            <div class="rec-row">
              <span class="label">Headroom</span
              ><span class="value">{{ rs().cpu?.requests?.headroom || 0 }}%</span>
            </div>
            <div class="rec-row">
              <span class="label">Min</span
              ><span class="value">{{ rs().cpu?.requests?.minAllowed || '-' }}</span>
            </div>
            <div class="rec-row">
              <span class="label">Max</span
              ><span class="value">{{ rs().cpu?.requests?.maxAllowed || '-' }}</span>
            </div>
            <div class="rec-row">
              <span class="label">Keep request</span
              ><span class="value">{{ rs().cpu?.requests?.keepRequest ? 'yes' : 'no' }}</span>
            </div>
            <div class="rec-row">
              <span class="label">Limits</span
              ><span class="value">{{ limitsLabel(rs().cpu?.limits) }}</span>
            </div>
            <div class="rec-row">
              <span class="label">When capped</span
              ><span class="value">{{ whenCappedLabel(rs().cpu?.limits?.whenCapped) }}</span>
            </div>
          </div>
        </div>
        <div>
          <div class="section-label">Memory</div>
          <div class="rec-card">
            <div class="rec-row">
              <span class="label">Window</span
              ><span class="value">{{ rs().memory?.window || '168h' }}</span>
            </div>
            <div class="rec-row">
              <span class="label">Percentile</span
              ><span class="value">{{ rs().memory?.requests?.percentile || 95 }}%</span>
            </div>
            <div class="rec-row">
              <span class="label">Surge hold</span
              ><span class="value">{{ surgeHoldLabel(rs().memory?.requests?.surgeHold) }}</span>
            </div>
            <div class="rec-row">
              <span class="label">Headroom</span
              ><span class="value">{{ rs().memory?.requests?.headroom || 0 }}%</span>
            </div>
            <div class="rec-row">
              <span class="label">Min</span
              ><span class="value">{{ rs().memory?.requests?.minAllowed || '-' }}</span>
            </div>
            <div class="rec-row">
              <span class="label">Max</span
              ><span class="value">{{ rs().memory?.requests?.maxAllowed || '-' }}</span>
            </div>
            <div class="rec-row">
              <span class="label">Keep request</span
              ><span class="value">{{ rs().memory?.requests?.keepRequest ? 'yes' : 'no' }}</span>
            </div>
            <div class="rec-row">
              <span class="label">Limits</span
              ><span class="value">{{ limitsLabel(rs().memory?.limits) }}</span>
            </div>
            <div class="rec-row">
              <span class="label">When capped</span
              ><span class="value">{{ whenCappedLabel(rs().memory?.limits?.whenCapped) }}</span>
            </div>
          </div>
        </div>
      </div>
      <div class="mt-3">
        <div class="rec-row">
          <span class="label">Update mode</span>
          <span class="value">{{ updateModes(kinds, updateTypes()) }}</span>
        </div>
        <div class="rec-row">
          <span class="label">Ignore safe-to-evict annotations</span>
          <span class="value">{{
            eviction().ignoreAutoscalerSafeToEvictAnnotations ? 'yes' : 'no'
          }}</span>
        </div>
        <div class="rec-row">
          <span class="label">Last Ready pod</span>
          <span class="value">{{
            eviction().lastReadyPod === 'Evict' ? 'evicted' : 'never evicted'
          }}</span>
        </div>
        <div class="rec-row">
          <span class="label">Applied to running pods</span>
          <span class="value" data-test="maintenance">{{
            maintenanceLabel(policy.maintenance)
          }}</span>
        </div>
        <div class="rec-row">
          <span class="label">Exclude init containers</span>
          <span class="value">{{ excludeInit() ? 'yes' : 'no' }}</span>
        </div>
        <div class="rec-row">
          <span class="label">Fit requests to the largest node the pod can land on</span>
          <span class="value" data-test="node-fit">{{ fitsLargestNode() ? 'yes' : 'no' }}</span>
        </div>
        <div class="rec-row">
          <span class="label">Size DaemonSets</span>
          <span class="value" data-test="daemonset-sizing">{{
            sizesDaemonSetsPerNodeSize() ? 'per node size' : 'over all nodes'
          }}</span>
        </div>
        <div class="rec-row">
          <span class="label">Keep integer CPU</span>
          <span class="value" data-test="integer-cpu">{{ keepsIntegerCPU() ? 'yes' : 'no' }}</span>
        </div>
        <div class="rec-row">
          <span class="label">Autoscaler coordination</span>
          <span class="value">
            {{ autoscalerCoord().enabled ? 'enabled' : 'disabled' }}
            <template v-if="autoscalerCoord().replicaBudgetAnchor !== undefined">
              · replicaBudgetAnchor: {{ autoscalerCoord().replicaBudgetAnchor }}
            </template>
          </span>
        </div>
      </div>
    </div>

    <div class="card">
      <div class="card-header">
        <h2>Selector</h2>
      </div>
      <div class="rec-row">
        <span class="label">Namespaces</span>
        <span class="value">
          <template v-if="(selector().namespaces || []).length">
            <span
              v-for="ns in selector().namespaces"
              :key="ns"
              class="badge badge-blue"
              style="margin-right: 4px"
              >{{ ns }}</span
            >
          </template>
          <template v-else>all namespaces</template>
        </span>
      </div>
      <div class="rec-row">
        <span class="label">matchLabels</span>
        <span class="value">
          <template
            v-if="
              selector().labelSelector?.matchLabels &&
              Object.keys(selector().labelSelector!.matchLabels!).length
            "
          >
            <code
              v-for="(v, k) in selector().labelSelector!.matchLabels"
              :key="k"
              style="margin-right: 6px"
              >{{ k }}={{ v }}</code
            >
          </template>
          <template v-else>-</template>
        </span>
      </div>
      <div class="rec-row">
        <span class="label">matchExpressions</span>
        <span class="value">
          <template v-if="matchExprs().length">
            <code v-for="e in matchExprs()" :key="e" style="margin-right: 6px">{{ e }}</code>
          </template>
          <template v-else>-</template>
        </span>
      </div>
    </div>

    <div class="card">
      <div class="card-header">
        <h2>Effectiveness over time</h2>
        <TimeRangePicker v-model="range" />
      </div>
      <div
        v-if="cpuEffectivenessSeries().length || memEffectivenessSeries().length"
        class="chart-grid"
      >
        <div>
          <div class="section-label">CPU</div>
          <TrendChart
            v-if="cpuEffectivenessSeries().length"
            :series="cpuEffectivenessSeries()"
            unit=" cores"
            :height="220"
            :window="trendWindow"
          />
          <EmptyState
            v-else
            compact
            icon="chart"
            message="Insufficient data — check back in 24h."
          />
        </div>
        <div>
          <div class="section-label">Memory</div>
          <TrendChart
            v-if="memEffectivenessSeries().length"
            :series="memEffectivenessSeries()"
            unit=""
            :height="220"
            :window="trendWindow"
            :y-format="formatBytes"
          />
          <EmptyState
            v-else
            compact
            icon="chart"
            message="Insufficient data — check back in 24h."
          />
        </div>
      </div>
      <EmptyState v-else compact icon="chart" message="Insufficient data — check back in 24h." />
    </div>

    <div class="card">
      <div class="card-header">
        <h2>Matched Workloads</h2>
        <div class="filter-bar">
          <Combobox
            v-if="(workloadData.namespaces || []).length > 1"
            v-model="nsFilter"
            :options="workloadData.namespaces || []"
            placeholder="Namespace…"
            all-label="All namespaces"
          />
          <input
            type="text"
            placeholder="Search by name..."
            :value="searchInput"
            @input="onSearch(($event.target as HTMLInputElement).value)"
          />
          <button
            class="btn btn-secondary btn-sm"
            type="button"
            data-test="reset-filters"
            :disabled="!hasFilters"
            @click="clearFilters"
          >
            Reset filters
          </button>
          <span class="badge badge-blue">{{ workloadData.total }} workloads</span>
          <button class="btn btn-primary btn-sm" @click="runBatchSimulate">Simulate All</button>
        </div>
      </div>

      <EmptyState
        v-if="sortedWorkloads().length === 0"
        compact
        :message="
          hasFilters
            ? 'No workloads match the current filters.'
            : 'No workloads matched by this policy yet.'
        "
      >
        <template v-if="hasFilters" #actions>
          <button class="btn btn-secondary btn-sm" type="button" @click="clearFilters">
            Clear filters
          </button>
        </template>
      </EmptyState>
      <template v-else>
        <div class="table-wrap">
          <table>
            <thead>
              <tr>
                <th class="sort-header" @click="sort('namespace')">
                  Namespace<span>{{ sortArrow('namespace') }}</span>
                </th>
                <th class="sort-header" @click="sort('kind')">
                  Kind<span>{{ sortArrow('kind') }}</span>
                </th>
                <th class="sort-header" @click="sort('name')">
                  Name<span>{{ sortArrow('name') }}</span>
                </th>
                <th>Risk</th>
                <th class="sort-header" @click="sort('stalePods')">
                  Drift<span>{{ sortArrow('stalePods') }}</span>
                </th>
                <th>Containers</th>
                <th>CPU Req</th>
                <th>Mem Req</th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="w in sortedWorkloads()"
                :key="w.namespace + '/' + w.name"
                @click="openRow(workloadPath(w), $event)"
                @auxclick="openRow(workloadPath(w), $event)"
              >
                <td style="color: var(--text-dim)">{{ w.namespace }}</td>
                <td>
                  <span class="kind-badge" :class="'kind-' + w.kind">{{ w.kind }}</span>
                </td>
                <td style="font-weight: 600">
                  <RouterLink :to="workloadPath(w)" class="row-link" @click.stop @auxclick.stop>{{
                    w.name
                  }}</RouterLink>
                  <span v-if="w.departed" class="badge badge-dim gap-2" :title="w.lastSeenAt"
                    >Departed<template v-if="w.lastSeenAt">
                      · last seen {{ timeAgo(w.lastSeenAt) }}</template
                    ></span
                  >
                </td>
                <td><RiskBadge :state="w.riskState" /></td>
                <td>
                  <code v-if="w.stalePods">{{
                    w.totalPods ? `${w.stalePods}/${w.totalPods}` : w.stalePods
                  }}</code
                  ><span v-else style="color: var(--text-dim)">-</span>
                  <WithheldMark :withheld="w.withheld" />
                </td>
                <td style="color: var(--text-dim)">
                  {{ w.containers.map((c) => c.name).join(', ') }}
                </td>
                <td>
                  <code>{{ w.containers.map((c) => c.cpuRequest || '-').join(', ') }}</code>
                </td>
                <td>
                  <code>{{ w.containers.map((c) => c.memoryRequest || '-').join(', ') }}</code>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <div v-if="totalPages() > 1" class="pagination">
          <button :disabled="page <= 1" @click="page--">Previous</button>
          <span>Page {{ page }} of {{ totalPages() }}</span>
          <button :disabled="page >= totalPages()" @click="page++">Next</button>
        </div>
      </template>
    </div>

    <!-- Batch simulation results -->
    <LoadingState v-if="batchLoading" message="Simulating all workloads…" />
    <ErrorState v-else-if="batchError" :message="batchError" @retry="runBatchSimulate" />
    <div v-else-if="batchData" class="card">
      <div class="card-header"><h2>Batch Simulation Results</h2></div>
      <div class="stats-row" style="margin-bottom: 16px">
        <div class="stat-card">
          <div class="stat-label">CPU Savings</div>
          <div class="stat-value" :class="savingsClass(batchData.cpu.savingsMillis)">
            {{ batchData.cpu.savingsFormatted }}
          </div>
          <div class="stat-detail">
            {{ batchData.cpu.currentFormatted }} &rarr; {{ batchData.cpu.recommendedFormatted }}
          </div>
        </div>
        <div class="stat-card">
          <div class="stat-label">Memory Savings</div>
          <div class="stat-value" :class="savingsClass(batchData.memory.savingsMillis)">
            {{ batchData.memory.savingsFormatted }}
          </div>
          <div class="stat-detail">
            {{ batchData.memory.currentFormatted }} &rarr;
            {{ batchData.memory.recommendedFormatted }}
          </div>
        </div>
      </div>
      <div class="table-wrap">
        <table>
          <thead>
            <tr>
              <th>Namespace</th>
              <th>Kind</th>
              <th>Name</th>
              <th>Container</th>
              <th>CPU</th>
              <th>Memory</th>
            </tr>
          </thead>
          <tbody>
            <template v-for="w in batchData.workloads" :key="w.namespace + '/' + w.name">
              <tr v-if="w.error">
                <td style="color: var(--text-dim)">{{ w.namespace }}</td>
                <td>
                  <span class="kind-badge" :class="'kind-' + w.kind">{{ w.kind }}</span>
                </td>
                <td>{{ w.name }}</td>
                <td colspan="3" style="color: var(--red)">{{ w.error }}</td>
              </tr>
              <template v-else>
                <tr v-for="(c, cname, idx) in w.containers" :key="cname">
                  <td
                    v-if="idx === 0"
                    :rowspan="Object.keys(w.containers!).length"
                    style="color: var(--text-dim)"
                  >
                    {{ w.namespace }}
                  </td>
                  <td v-if="idx === 0" :rowspan="Object.keys(w.containers!).length">
                    <span class="kind-badge" :class="'kind-' + w.kind">{{ w.kind }}</span>
                  </td>
                  <td
                    v-if="idx === 0"
                    :rowspan="Object.keys(w.containers!).length"
                    style="font-weight: 600"
                  >
                    {{ w.name }}
                    <span
                      v-if="w.outcome && w.outcome !== 'Computed'"
                      class="badge"
                      data-test="batch-outcome"
                      title="Not counted in the savings: the controller would not apply it"
                      >{{ outcomeLabel(w.outcome) }}</span
                    >
                  </td>
                  <td style="color: var(--accent-light); font-family: monospace; font-size: 12px">
                    {{ cname }}
                  </td>
                  <td>
                    <ResourceDiff
                      :current="c.currentCpu"
                      :recommended="c.recommendedCpu"
                      resource-type="cpu"
                    />
                  </td>
                  <td>
                    <ResourceDiff
                      :current="c.currentMemory"
                      :recommended="c.recommendedMemory"
                      resource-type="memory"
                    />
                  </td>
                </tr>
              </template>
            </template>
          </tbody>
        </table>
      </div>
    </div>
  </template>

  <YamlPreviewModal
    :open="yamlOpen"
    title="Policy spec"
    :yaml="renderYaml(policy)"
    @close="yamlOpen = false"
  />
</template>
