import { mount } from '@vue/test-utils'
import { describe, it, expect } from 'vitest'
import NodeSizeVariants from './NodeSizeVariants.vue'
import type { NodeSizeVariant } from '../lib/api'

const hourAgo = () => new Date(Date.now() - 3600 * 1000).toISOString()

const small = (): NodeSizeVariant => ({
  nodeSize: '8c-32Gi',
  nodes: 2,
  since: hourAgo(),
  trusted: true,
  containers: {
    main: { cpuRequest: '200m', memoryRequest: '100Mi', memoryLimit: '100Mi' },
  },
  trace: {
    main: {
      cpu: {
        request: [
          { stage: 'percentile', value: '180m' },
          { stage: 'nodeFit', value: '200m' },
        ],
      },
    },
  },
})

const large = (): NodeSizeVariant => ({
  nodeSize: '64c-256Gi',
  nodes: 1,
  since: hourAgo(),
  trusted: false,
})

function mountTable(variants: NodeSizeVariant[], initContainers?: string[]) {
  return mount(NodeSizeVariants, { props: { variants, initContainers } })
}

// The text of each cell of the rows of one node size, traces left out.
function rowsOf(w: ReturnType<typeof mountTable>, size: string): string[][] {
  return w
    .findAll(`tbody[data-size="${size}"] > tr:not(.variant-trace)`)
    .map((tr) => tr.findAll('td').map((td) => td.text().replace(/\s+/g, ' ')))
}

describe('NodeSizeVariants', () => {
  it('shows a trusted size with its node count, since when it is seen, and its values per container', () => {
    const w = mountTable([small()])

    expect(rowsOf(w, '8c-32Gi')).toEqual([
      ['8c-32Gi seen since 1 hour ago', '2', 'main', '200m', '–', '100Mi', '100Mi'],
    ])
    expect(w.find('[data-test="untrusted"]').exists()).toBe(false)
  })

  it('shows the trace of a trusted size through the trace component, fitted to its own nodes', () => {
    const w = mountTable([small()])

    const trace = w.find('tbody[data-size="8c-32Gi"] tr.variant-trace')
    const stages = trace.findAll('[data-test="trace"] tbody tr').map((tr) => tr.find('td').text())
    expect(stages).toEqual(['Usage percentile', 'Fit to the 8c-32Gi nodes'])
  })

  it('shows a size that is not trusted yet without values, saying what its pods get', () => {
    const w = mountTable([large()])

    const [row] = rowsOf(w, '64c-256Gi')
    expect(row.slice(0, 2)).toEqual(['64c-256Gi', '1'])
    expect(row[2]).toContain('Not trusted yet')
    expect(row[2]).toContain('Pods on these nodes get the all-nodes Recommendation.')
    expect(row[2]).toContain('First seen 1 hour ago.')
    expect(w.find('.form-helper').text()).toContain(
      "trusted once the DaemonSet has had data for it for 4 hours, or for the Policy's longest window when that is shorter",
    )
    expect(w.find('[data-test="trace"]').exists()).toBe(false)
  })

  it('shows what the backend says of a size and derives nothing: values are not shown unless it is trusted', () => {
    const w = mountTable([{ ...small(), trusted: false }])

    expect(w.find('[data-test="untrusted"]').exists()).toBe(true)
    expect(w.text()).not.toContain('200m')
  })

  it('lists several sizes in the order given, each container on its own row, init containers last', () => {
    const multi: NodeSizeVariant = {
      ...small(),
      containers: {
        setup: { cpuRequest: '50m' },
        main: { cpuRequest: '200m', cpuLimitRemoved: true, memoryRequest: '100Mi' },
        agent: { cpuRequest: '10m', cpuLimit: '20m' },
      },
      trace: undefined,
    }
    const w = mountTable([multi, large()], ['setup'])

    expect(w.findAll('tbody').map((b) => b.attributes('data-size'))).toEqual([
      '8c-32Gi',
      '64c-256Gi',
    ])
    expect(rowsOf(w, '8c-32Gi')).toEqual([
      ['8c-32Gi seen since 1 hour ago', '2', 'agent', '10m', '20m', '–', '–'],
      ['', '', 'main', '200m', 'removed', '100Mi', '–'],
      ['', '', 'setup init', '50m', '–', '–', '–'],
    ])
  })

  it('shows a size with no node left, and no count when the nodes could not be read', () => {
    const w = mountTable([
      { ...small(), nodes: 0 },
      { ...large(), nodes: undefined },
    ])

    expect(w.findAll('[data-test="nodes"]').map((td) => td.text())).toEqual(['0', '–'])
  })
})
