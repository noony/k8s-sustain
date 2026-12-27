<script setup lang="ts">
import { computed } from 'vue'
import type { ContainerTrace, TraceStage } from '../lib/api'
import { parseCPUQuantity, parseMemoryQuantity } from '../lib/format'
import { limitModeOrder, limitModes } from '../lib/limits'

// nodeSize is set for the trace of a DaemonSet's variant, which is fitted to
// the nodes of its own size.
const props = defineProps<{ trace: ContainerTrace; nodeSize?: string }>()

type Format = (q: string) => string

function round(v: number, digits: number): number {
  return Number(v.toFixed(digits))
}

// One unit per resource so the stages read as a progression; the stored
// percentile is nanocore- or byte-precise.
const cpu: Format = (q) => `${round(parseCPUQuantity(q) * 1000, 2)}m`
const mem: Format = (q) => `${round(parseMemoryQuantity(q) / 2 ** 20, 1)}Mi`

// A stage missing here is shown under its own name: a new stage needs no
// change to render.
const stageLabels: Record<string, string> = {
  percentile: 'Usage percentile',
  surge: 'Level held (surge)',
  oomFloor: 'OOM floor',
  headroom: 'With headroom',
  clamp: 'Min/max clamp',
  coordination: 'Autoscaler coordination',
  nodeFit: 'Fit to the largest node the pod can land on',
  integerCPU: 'Rounded to integer CPU',
  retained: 'Kept for lack of data',
  ...Object.fromEntries(limitModeOrder.map((m) => [m, limitModes[m].stageLabel])),
  guard: 'Limit raised to the request',
}

// The stages that run on either side under the same name.
const sidedLabels: Record<string, { request: string; limit: string }> = {
  limitRange: {
    request: 'Request within the LimitRange',
    limit: 'Limit within the LimitRange',
  },
  capped: {
    request: 'Request raised for a capped limit',
    limit: 'Limit raised above the cap',
  },
}

function cell(st: TraceStage | undefined, fmt: Format): string | undefined {
  if (!st) return undefined
  const value = st.removed ? 'removed' : st.value ? fmt(st.value) : 'none'
  const facts = Object.entries(st.facts ?? {})
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, v]) => `${k}: ${v}`)
  return [value, ...facts].join(' · ')
}

// CPU and memory need not run the same stages (the OOM floor is memory's), so
// each row goes where its stage ran in the trace that has it.
function mergeOrder(...lists: string[][]): string[] {
  const out: string[] = []
  for (const list of lists) {
    let at = out.length
    for (const name of list) {
      const i = out.indexOf(name)
      if (i >= 0) {
        at = i + 1
        continue
      }
      out.splice(at, 0, name)
      at++
    }
  }
  return out
}

function label(name: string, key: 'request' | 'limit'): string {
  if (sidedLabels[name]) return sidedLabels[name][key]
  if (name === 'nodeFit' && props.nodeSize) return `Fit to the ${props.nodeSize} nodes`
  return stageLabels[name] ?? name
}

function side(key: 'request' | 'limit') {
  const c = props.trace.cpu?.[key] ?? []
  const m = props.trace.memory?.[key] ?? []
  return mergeOrder(
    c.map((s) => s.stage),
    m.map((s) => s.stage),
  ).map((name) => ({
    key: `${key}:${name}`,
    label: label(name, key),
    cpu: cell(
      c.find((s) => s.stage === name),
      cpu,
    ),
    memory: cell(
      m.find((s) => s.stage === name),
      mem,
    ),
  }))
}

const rows = computed(() => [...side('request'), ...side('limit')])
</script>

<template>
  <details v-if="rows.length > 0" class="trace">
    <summary>How this was computed</summary>
    <table class="trace-table" data-test="trace">
      <thead>
        <tr>
          <th>Stage</th>
          <th>CPU</th>
          <th>Memory</th>
        </tr>
      </thead>
      <tbody>
        <tr v-for="r in rows" :key="r.key" :data-stage="r.key">
          <td>{{ r.label }}</td>
          <td>{{ r.cpu ?? '–' }}</td>
          <td>{{ r.memory ?? '–' }}</td>
        </tr>
      </tbody>
    </table>
  </details>
</template>
