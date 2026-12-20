<script setup lang="ts">
import type { NodeSizeVariant, RecommendationContainer } from '../lib/api'
import { timeAgo } from '../lib/format'
import RecommendationTrace from './RecommendationTrace.vue'
import RetainedMark from './RetainedMark.vue'

const props = defineProps<{
  variants: NodeSizeVariant[]
  initContainers?: string[]
}>()

function containersOf(v: NodeSizeVariant): [string, RecommendationContainer][] {
  const inits = new Set(props.initContainers ?? [])
  const all = Object.entries(v.containers ?? {}).sort(([a], [b]) => a.localeCompare(b))
  return [...all.filter(([name]) => !inits.has(name)), ...all.filter(([name]) => inits.has(name))]
}

function isInit(name: string): boolean {
  return (props.initContainers ?? []).includes(name)
}

function nodesLabel(v: NodeSizeVariant): string {
  return v.nodes == null ? '–' : String(v.nodes)
}

function limit(value: string | undefined, removed: boolean | undefined): string {
  return removed ? 'removed' : (value ?? '–')
}
</script>

<template>
  <div class="card" data-test="node-sizes">
    <div class="card-header"><h2>By node size</h2></div>
    <p class="form-helper">
      A pod of this DaemonSet gets the values of its node's size, computed from the pods on nodes of
      that size alone. A size that is not trusted yet has no values of its own: its pods get the
      all-nodes Recommendation. A size is trusted once the DaemonSet has had data for it for 4
      hours, or for the Policy's longest window when that is shorter.
    </p>
    <div class="table-wrap">
      <table class="variants-table">
        <thead>
          <tr>
            <th>Node size</th>
            <th>Nodes</th>
            <th>Container</th>
            <th>CPU request</th>
            <th>CPU limit</th>
            <th>Memory request</th>
            <th>Memory limit</th>
          </tr>
        </thead>
        <tbody v-for="v in variants" :key="v.nodeSize" :data-size="v.nodeSize">
          <tr v-if="!v.trusted" data-test="untrusted">
            <td class="text-mono">{{ v.nodeSize }}</td>
            <td class="text-mono" data-test="nodes">{{ nodesLabel(v) }}</td>
            <td colspan="5" class="text-dim">
              <span class="badge badge-dim">Not trusted yet</span>
              Pods on these nodes get the all-nodes Recommendation.
              <span v-if="v.since" :title="v.since">First seen {{ timeAgo(v.since) }}.</span>
            </td>
          </tr>
          <template v-for="([cname, rec], i) in containersOf(v)" v-else :key="cname">
            <tr :data-container="cname" :class="{ 'has-trace': v.trace?.[cname] }">
              <td class="text-mono">
                <template v-if="i === 0">
                  {{ v.nodeSize }}
                  <div v-if="v.since" class="text-dim variant-since" :title="v.since">
                    seen since {{ timeAgo(v.since) }}
                  </div>
                </template>
              </td>
              <td class="text-mono" data-test="nodes">{{ i === 0 ? nodesLabel(v) : '' }}</td>
              <td class="text-mono">
                {{ cname }}
                <span v-if="isInit(cname)" class="badge">init</span>
              </td>
              <td class="text-mono">
                {{ rec.cpuRequest ?? '–' }} <RetainedMark :since="v.retained?.[cname]?.cpu" />
              </td>
              <td class="text-mono">{{ limit(rec.cpuLimit, rec.cpuLimitRemoved) }}</td>
              <td class="text-mono">
                {{ rec.memoryRequest ?? '–' }} <RetainedMark :since="v.retained?.[cname]?.memory" />
              </td>
              <td class="text-mono">{{ limit(rec.memoryLimit, rec.memoryLimitRemoved) }}</td>
            </tr>
            <tr v-if="v.trace?.[cname]" class="variant-trace">
              <td colspan="2"></td>
              <td colspan="5">
                <RecommendationTrace :trace="v.trace[cname]" :node-size="v.nodeSize" />
              </td>
            </tr>
          </template>
        </tbody>
      </table>
    </div>
  </div>
</template>
