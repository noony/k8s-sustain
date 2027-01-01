import { mount } from '@vue/test-utils'
import { describe, it, expect } from 'vitest'
import RecommendationTrace from './RecommendationTrace.vue'
import type { ContainerTrace } from '../lib/api'

function cells(trace: ContainerTrace): Record<string, string[]> {
  const w = mount(RecommendationTrace, { props: { trace } })
  const out: Record<string, string[]> = {}
  for (const row of w.findAll('tbody tr')) {
    const [stage, ...values] = row.findAll('td').map((td) => td.text())
    out[stage] = values
  }
  return out
}

function stages(trace: ContainerTrace): string[] {
  const w = mount(RecommendationTrace, { props: { trace } })
  return w.findAll('tbody tr').map((row) => row.attributes('data-stage') ?? '')
}

describe('RecommendationTrace', () => {
  it('shows each stage per resource in one unit, with its facts', () => {
    const got = cells({
      cpu: {
        request: [
          { stage: 'percentile', value: '123400u' },
          { stage: 'headroom', value: '136m' },
          { stage: 'clamp', value: '150m' },
          {
            stage: 'coordination',
            value: '414m',
            facts: { replicaFactor: '2', overheadFactor: '1.375' },
          },
        ],
        limit: [{ stage: 'equalsToRequest', value: '414m' }],
      },
      memory: {
        request: [
          { stage: 'percentile', value: '104857600' },
          { stage: 'headroom', value: '110Mi' },
          { stage: 'clamp', value: '110Mi' },
        ],
        limit: [{ stage: 'keepLimit' }],
      },
    })

    expect(got['Usage percentile']).toEqual(['123.4m', '100Mi'])
    expect(got['With headroom']).toEqual(['136m', '110Mi'])
    expect(got['Min/max clamp']).toEqual(['150m', '110Mi'])
    expect(got['Autoscaler coordination']).toEqual([
      '414m · overheadFactor: 1.375 · replicaFactor: 2',
      '–',
    ])
    expect(got['Limit equal to request']).toEqual(['414m', '–'])
    expect(got['Limit kept']).toEqual(['–', 'none'])
    expect(got['OOM floor']).toBeUndefined()
  })

  it('names the surge next to the percentile, with its hold and whether it set the request', () => {
    const got = cells({
      cpu: {
        request: [
          { stage: 'percentile', value: '123400u' },
          { stage: 'surge', value: '400m', facts: { hold: '24h', determined: 'true' } },
          { stage: 'headroom', value: '440m' },
        ],
      },
      memory: {
        request: [
          { stage: 'percentile', value: '104857600' },
          { stage: 'headroom', value: '110Mi' },
        ],
      },
    })

    expect(Object.keys(got)).toEqual(['Usage percentile', 'Level held (surge)', 'With headroom'])
    expect(got['Level held (surge)']).toEqual(['400m · determined: true · hold: 24h', '–'])
  })

  it('names the fit to the largest node the pod can land on and shows what it judged', () => {
    const got = cells({
      cpu: {
        request: [
          { stage: 'clamp', value: '4500m' },
          {
            stage: 'nodeFit',
            value: '4',
            facts: { capacity: '4', podRequest: '4500m', candidates: '3' },
          },
        ],
      },
    })

    expect(got['Fit to the largest node the pod can land on']).toEqual([
      '4000m · candidates: 3 · capacity: 4 · podRequest: 4500m',
      '–',
    ])
  })

  it('names the rounding to integer CPU and shows what it rounded and what bounded it', () => {
    const got = cells({
      cpu: {
        request: [
          { stage: 'clamp', value: '2100m' },
          { stage: 'integerCPU', value: '2', facts: { from: '2100m', bounded: 'maxAllowed' } },
        ],
      },
    })

    expect(got['Rounded to integer CPU']).toEqual([
      '2000m · bounded: maxAllowed · from: 2100m',
      '–',
    ])
  })

  it('names the LimitRange stage by the side it bound, with the bound that moved the value', () => {
    const got = cells({
      cpu: {
        request: [
          { stage: 'clamp', value: '3' },
          { stage: 'limitRange', value: '2', facts: { max: '2' } },
        ],
        limit: [
          { stage: 'requestsLimitsRatio', value: '6', facts: { ratio: '3' } },
          { stage: 'limitRange', value: '2', facts: { max: '2', ratio: '1500m' } },
        ],
      },
    })

    expect(got['Request within the LimitRange']).toEqual(['2000m · max: 2', '–'])
    expect(got['Limit within the LimitRange']).toEqual(['2000m · max: 2 · ratio: 1500m', '–'])
  })

  it('names the capped stage by the side it raised, with the limit the container was capped at', () => {
    const got = cells({
      cpu: {
        request: [{ stage: 'percentile', value: '400m' }],
        limit: [
          { stage: 'keepLimit', value: '1' },
          { stage: 'capped', value: '1200m', facts: { cappedAtLimit: '1' } },
        ],
      },
      memory: {
        request: [
          { stage: 'percentile', value: '100Mi' },
          {
            stage: 'capped',
            value: '200Mi',
            facts: { cappedAtLimit: '256Mi', bounded: 'ceiling', determined: 'true' },
          },
        ],
        limit: [{ stage: 'equalsToRequest', value: '200Mi' }],
      },
    })

    expect(got['Limit raised above the cap']).toEqual(['1200m · cappedAtLimit: 1', '–'])
    expect(got['Request raised for a capped limit']).toEqual([
      '–',
      '200Mi · bounded: ceiling · cappedAtLimit: 256Mi · determined: true',
    ])
  })

  it('lists request stages then limit stages, each resource in its own order', () => {
    expect(
      stages({
        cpu: {
          request: [
            { stage: 'percentile', value: '100m' },
            { stage: 'headroom', value: '100m' },
            { stage: 'clamp', value: '100m' },
          ],
          limit: [{ stage: 'noLimit', removed: true }],
        },
        memory: {
          request: [
            { stage: 'percentile', value: '100Mi' },
            { stage: 'oomFloor', value: '240Mi', facts: { determined: 'true' } },
            { stage: 'headroom', value: '240Mi' },
            { stage: 'clamp', value: '240Mi' },
          ],
          limit: [
            { stage: 'keepLimit', value: '200Mi' },
            { stage: 'guard', value: '240Mi' },
          ],
        },
      }),
    ).toEqual([
      'request:percentile',
      'request:oomFloor',
      'request:headroom',
      'request:clamp',
      'limit:noLimit',
      'limit:keepLimit',
      'limit:guard',
    ])
  })

  it('renders a stage it has no name for under its own name, facts as they are', () => {
    const got = cells({
      memory: {
        request: [{ stage: 'clamp', value: '256Mi' }],
        limit: [
          { stage: 'keepLimit', value: '256Mi' },
          { stage: 'burst', value: '512Mi', facts: { factor: '2', determined: 'true' } },
          { stage: 'noLimit', removed: true },
        ],
      },
    })

    expect(got['burst']).toEqual(['–', '512Mi · determined: true · factor: 2'])
    expect(got['Limit removed']).toEqual(['–', 'removed'])
  })

  it("names the node fit of a DaemonSet's variant after the node size it is fitted to", () => {
    const trace: ContainerTrace = { cpu: { request: [{ stage: 'nodeFit', value: '2' }] } }

    expect(Object.keys(cells(trace))).toEqual(['Fit to the largest node the pod can land on'])
    const w = mount(RecommendationTrace, { props: { trace, nodeSize: '8c-32Gi' } })
    expect(w.find('tbody td').text()).toBe('Fit to the 8c-32Gi nodes')
  })

  it('renders nothing for an empty trace', () => {
    const w = mount(RecommendationTrace, { props: { trace: {} } })
    expect(w.find('[data-test="trace"]').exists()).toBe(false)
  })
})
