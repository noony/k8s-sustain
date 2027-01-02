import { mount, flushPromises, type VueWrapper } from '@vue/test-utils'
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import PolicyDetailView from './PolicyDetailView.vue'
import * as api from '../lib/api'
import * as kindsLib from '../lib/kinds'
import { createRouter, createMemoryHistory, createWebHistory, type Router } from 'vue-router'

vi.mock('../lib/api', async (o) => ({ ...((await o()) as object), api: vi.fn() }))
vi.mock('../lib/kinds', async (o) => ({ ...((await o()) as object), getKinds: vi.fn() }))

const kinds = [
  { name: 'Deployment', updateField: 'deployment', inPlaceOnly: false },
  { name: 'CronJob', updateField: 'cronJob', inPlaceOnly: true },
  { name: 'Widget', updateField: 'widget', inPlaceOnly: false },
]

describe('PolicyDetailView', () => {
  beforeEach(() => {
    ;(kindsLib.getKinds as any).mockResolvedValue(kinds)
  })

  it('renders effectiveness chart band and view-as-yaml button', async () => {
    ;(api.api as any).mockImplementation((path: string) => {
      if (path === '/api/policies/p')
        return Promise.resolve({
          name: 'p',
          conditions: [],
          spec: { rightSizing: { resourcesConfigs: { cpu: {}, memory: {} } } },
          effectivenessSeries: { cpu: [], memory: [] },
        })
      if (path.startsWith('/api/policies/p/workloads'))
        return Promise.resolve({ items: [], total: 0, pageSize: 50 })
      return Promise.resolve({})
    })
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/:catchAll(.*)', component: { template: '<div/>' } }],
    })
    const w = mount(PolicyDetailView, {
      props: { name: 'p' },
      global: { plugins: [router], stubs: ['router-link', 'StatusBadge', 'TrendChart'] },
    })
    await flushPromises()
    expect(w.text()).toContain('Effectiveness')
    expect(w.text()).toContain('View as YAML')
  })

  it("labels each resource's limits by the strategy the recommender runs", async () => {
    ;(api.api as any).mockImplementation((path: string) => {
      if (path.startsWith('/api/policies/p/workloads'))
        return Promise.resolve({ items: [], total: 0, pageSize: 50 })
      if (path.startsWith('/api/policies/p'))
        return Promise.resolve({
          name: 'p',
          conditions: [],
          spec: {
            rightSizing: {
              resourcesConfigs: { cpu: {}, memory: { limits: { requestsLimitsRatio: 1.5 } } },
            },
          },
          effectivenessSeries: { cpu: [], memory: [] },
        })
      return Promise.resolve({})
    })
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/:catchAll(.*)', component: { template: '<div/>' } }],
    })
    const w = mount(PolicyDetailView, {
      props: { name: 'p' },
      global: { plugins: [router], stubs: ['router-link', 'StatusBadge', 'TrendChart'] },
    })
    await flushPromises()
    const limits = w
      .findAll('.rec-row')
      .filter((r) => r.find('.label').text() === 'Limits')
      .map((r) => r.find('.value').text())
    expect(limits).toEqual(['Keep existing limit', 'Multiple of request (×1.5)'])
  })

  it("says what the policy's maintenance windows allow now", async () => {
    ;(api.api as any).mockImplementation((path: string) => {
      if (path.startsWith('/api/policies/p/workloads'))
        return Promise.resolve({ items: [], total: 0, pageSize: 50 })
      return Promise.resolve({
        name: 'p',
        conditions: [],
        spec: { rightSizing: {} },
        maintenance: {
          allowed: 'Nothing',
          changesAt: '2027-01-04T22:00:00+01:00',
          changesTo: 'Everything',
          timeZone: 'Europe/Paris',
        },
        effectivenessSeries: { cpu: [], memory: [] },
      })
    })
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/:catchAll(.*)', component: { template: '<div/>' } }],
    })
    const w = mount(PolicyDetailView, {
      props: { name: 'p' },
      global: { plugins: [router], stubs: ['router-link', 'StatusBadge', 'TrendChart'] },
    })
    await flushPromises()
    expect(w.find('[data-test="maintenance"]').text()).toBe(
      'nothing now, everything from 2027-01-04 22:00 (Europe/Paris)',
    )
  })

  it("shows each resource's surge hold: the default, or off", async () => {
    ;(api.api as any).mockImplementation((path: string) => {
      if (path.startsWith('/api/policies/p/workloads'))
        return Promise.resolve({ items: [], total: 0, pageSize: 50 })
      if (path.startsWith('/api/policies/p'))
        return Promise.resolve({
          name: 'p',
          conditions: [],
          spec: {
            rightSizing: {
              resourcesConfigs: { cpu: { requests: { surgeHold: '0' } }, memory: {} },
            },
          },
          effectivenessSeries: { cpu: [], memory: [] },
        })
      return Promise.resolve({})
    })
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/:catchAll(.*)', component: { template: '<div/>' } }],
    })
    const w = mount(PolicyDetailView, {
      props: { name: 'p' },
      global: { plugins: [router], stubs: ['router-link', 'StatusBadge', 'TrendChart'] },
    })
    await flushPromises()
    const holds = w
      .findAll('.rec-row')
      .filter((r) => r.find('.label').text() === 'Surge hold')
      .map((r) => r.find('.value').text())
    expect(holds).toEqual(['Off', '24h'])
  })

  it('shows what each resource does when capped: a raise by default, or nothing', async () => {
    ;(api.api as any).mockImplementation((path: string) => {
      if (path.startsWith('/api/policies/p/workloads'))
        return Promise.resolve({ items: [], total: 0, pageSize: 50 })
      if (path.startsWith('/api/policies/p'))
        return Promise.resolve({
          name: 'p',
          conditions: [],
          spec: {
            rightSizing: {
              resourcesConfigs: { cpu: { limits: { whenCapped: 'Ignore' } }, memory: {} },
            },
          },
          effectivenessSeries: { cpu: [], memory: [] },
        })
      return Promise.resolve({})
    })
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/:catchAll(.*)', component: { template: '<div/>' } }],
    })
    const w = mount(PolicyDetailView, {
      props: { name: 'p' },
      global: { plugins: [router], stubs: ['router-link', 'StatusBadge', 'TrendChart'] },
    })
    await flushPromises()
    const rows = w
      .findAll('.rec-row')
      .filter((r) => r.find('.label').text() === 'When capped')
      .map((r) => r.find('.value').text())
    expect(rows).toEqual(['Ignore', 'Raise the limit'])
  })

  it('shows the update mode of every kind the server serves', async () => {
    ;(api.api as any).mockImplementation((path: string) => {
      if (path.startsWith('/api/policies/p/workloads'))
        return Promise.resolve({ items: [], total: 0, pageSize: 50 })
      if (path.startsWith('/api/policies/p'))
        return Promise.resolve({
          name: 'p',
          conditions: [],
          spec: { rightSizing: { update: { types: { widget: 'OnCreate', cronJob: 'Ongoing' } } } },
          effectivenessSeries: { cpu: [], memory: [] },
        })
      return Promise.resolve({})
    })
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/:catchAll(.*)', component: { template: '<div/>' } }],
    })
    const w = mount(PolicyDetailView, {
      props: { name: 'p' },
      global: { plugins: [router], stubs: ['router-link', 'StatusBadge', 'TrendChart'] },
    })
    await flushPromises()
    const mode = w.findAll('.rec-row').find((r) => r.find('.label').text() === 'Update mode')!
    expect(mode.find('.value').text()).toBe('CronJob: Ongoing (in place), Widget: OnCreate')
  })

  it('says whether the policy lets the last Ready pod of a workload be evicted', async () => {
    const lastReadyPod = async (eviction?: object) => {
      ;(api.api as any).mockImplementation((path: string) => {
        if (path.startsWith('/api/policies/p/workloads'))
          return Promise.resolve({ items: [], total: 0, pageSize: 50 })
        if (path.startsWith('/api/policies/p'))
          return Promise.resolve({
            name: 'p',
            conditions: [],
            spec: { rightSizing: { update: { eviction } } },
            effectivenessSeries: { cpu: [], memory: [] },
          })
        return Promise.resolve({})
      })
      const router = createRouter({
        history: createMemoryHistory(),
        routes: [{ path: '/:catchAll(.*)', component: { template: '<div/>' } }],
      })
      const w = mount(PolicyDetailView, {
        props: { name: 'p' },
        global: { plugins: [router], stubs: ['router-link', 'StatusBadge', 'TrendChart'] },
      })
      await flushPromises()
      const row = w.findAll('.rec-row').find((r) => r.find('.label').text() === 'Last Ready pod')!
      return row.find('.value').text()
    }
    expect(await lastReadyPod()).toBe('never evicted')
    expect(await lastReadyPod({ lastReadyPod: 'Keep' })).toBe('never evicted')
    expect(await lastReadyPod({ lastReadyPod: 'Evict' })).toBe('evicted')
  })

  it('renders without the kinds, naming each managed kind by its raw key', async () => {
    ;(kindsLib.getKinds as any).mockRejectedValue(new Error('kinds unavailable'))
    ;(api.api as any).mockImplementation((path: string) => {
      if (path.startsWith('/api/policies/p/workloads'))
        return Promise.resolve({ items: [], total: 0, pageSize: 50 })
      if (path.startsWith('/api/policies/p'))
        return Promise.resolve({
          name: 'p',
          conditions: [],
          spec: { rightSizing: { update: { types: { widget: 'OnCreate', cronJob: 'Ongoing' } } } },
          effectivenessSeries: { cpu: [], memory: [] },
        })
      return Promise.resolve({})
    })
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/:catchAll(.*)', component: { template: '<div/>' } }],
    })
    const w = mount(PolicyDetailView, {
      props: { name: 'p' },
      global: { plugins: [router], stubs: ['router-link', 'StatusBadge', 'TrendChart'] },
    })
    await flushPromises()
    expect(w.find('[role="alert"]').exists()).toBe(false)
    const mode = w.findAll('.rec-row').find((r) => r.find('.label').text() === 'Update mode')!
    expect(mode.find('.value').text()).toBe('widget: OnCreate, cronJob: Ongoing')
  })

  it.each([
    ['Largest', 'yes'],
    ['Disabled', 'no'],
  ])(
    'says whether the policy fits requests to the largest node the pod can land on (%s)',
    async (nodeFit, want) => {
      ;(api.api as any).mockImplementation((path: string) => {
        if (path.startsWith('/api/policies/p/workloads'))
          return Promise.resolve({ items: [], total: 0, pageSize: 50 })
        if (path.startsWith('/api/policies/p'))
          return Promise.resolve({
            name: 'p',
            conditions: [],
            spec: { rightSizing: { nodeFit } },
            effectivenessSeries: { cpu: [], memory: [] },
          })
        return Promise.resolve({})
      })
      const router = createRouter({
        history: createMemoryHistory(),
        routes: [{ path: '/:catchAll(.*)', component: { template: '<div/>' } }],
      })
      const w = mount(PolicyDetailView, {
        props: { name: 'p' },
        global: { plugins: [router], stubs: ['router-link', 'StatusBadge', 'TrendChart'] },
      })
      await flushPromises()
      expect(w.find('[data-test="node-fit"]').text()).toBe(want)
    },
  )

  it.each([
    [true, 'yes'],
    [undefined, 'no'],
  ])('says whether the policy keeps integer CPU (%s)', async (keepIntegerCPU, want) => {
    ;(api.api as any).mockImplementation((path: string) => {
      if (path.startsWith('/api/policies/p/workloads'))
        return Promise.resolve({ items: [], total: 0, pageSize: 50 })
      if (path.startsWith('/api/policies/p'))
        return Promise.resolve({
          name: 'p',
          conditions: [],
          spec: { rightSizing: { keepIntegerCPU } },
          effectivenessSeries: { cpu: [], memory: [] },
        })
      return Promise.resolve({})
    })
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/:catchAll(.*)', component: { template: '<div/>' } }],
    })
    const w = mount(PolicyDetailView, {
      props: { name: 'p' },
      global: { plugins: [router], stubs: ['router-link', 'StatusBadge', 'TrendChart'] },
    })
    await flushPromises()
    expect(w.find('[data-test="integer-cpu"]').text()).toBe(want)
  })

  it.each([
    ['PerNodeSize', 'per node size'],
    [undefined, 'per node size'],
    ['AllNodes', 'over all nodes'],
  ])('says which nodes the policy sizes a DaemonSet over (%s)', async (daemonSetSizing, want) => {
    ;(api.api as any).mockImplementation((path: string) => {
      if (path.startsWith('/api/policies/p/workloads'))
        return Promise.resolve({ items: [], total: 0, pageSize: 50 })
      if (path.startsWith('/api/policies/p'))
        return Promise.resolve({
          name: 'p',
          conditions: [],
          spec: { rightSizing: { daemonSetSizing } },
          effectivenessSeries: { cpu: [], memory: [] },
        })
      return Promise.resolve({})
    })
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/:catchAll(.*)', component: { template: '<div/>' } }],
    })
    const w = mount(PolicyDetailView, {
      props: { name: 'p' },
      global: { plugins: [router], stubs: ['router-link', 'StatusBadge', 'TrendChart'] },
    })
    await flushPromises()
    expect(w.find('[data-test="daemonset-sizing"]').text()).toBe(want)
  })

  it('flags a batch row whose outcome keeps it out of the savings', async () => {
    const savings = {
      savingsMillis: 0,
      savingsFormatted: '0m',
      currentFormatted: '0m',
      recommendedFormatted: '0m',
    }
    ;(api.api as any).mockImplementation((path: string) => {
      if (path === '/api/policies/p')
        return Promise.resolve({
          name: 'p',
          conditions: [],
          spec: { rightSizing: { resourcesConfigs: { cpu: {}, memory: {} } } },
          effectivenessSeries: { cpu: [], memory: [] },
        })
      if (path.startsWith('/api/policies/p/workloads'))
        return Promise.resolve({ items: [], total: 0, pageSize: 50 })
      if (path === '/api/policies/p/batch-simulate')
        return Promise.resolve({
          cpu: savings,
          memory: savings,
          workloads: [
            {
              namespace: 'a',
              kind: 'Deployment',
              name: 'old',
              outcome: 'Computed',
              containers: { app: {} },
            },
            {
              namespace: 'a',
              kind: 'Deployment',
              name: 'new',
              outcome: 'TooYoung',
              containers: { app: {} },
            },
          ],
        })
      return Promise.resolve({})
    })
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/:catchAll(.*)', component: { template: '<div/>' } }],
    })
    const w = mount(PolicyDetailView, {
      props: { name: 'p' },
      global: { plugins: [router], stubs: ['router-link', 'StatusBadge', 'TrendChart'] },
    })
    await flushPromises()
    await w
      .findAll('button')
      .find((b) => b.text() === 'Simulate All')!
      .trigger('click')
    await flushPromises()
    const badges = w.findAll('[data-test="batch-outcome"]')
    expect(badges.map((b) => b.text())).toEqual(['Too young'])
  })

  describe('matched workloads list', () => {
    const policyBody = {
      name: 'p',
      conditions: [],
      spec: { rightSizing: { resourcesConfigs: { cpu: {}, memory: {} } } },
      effectivenessSeries: { cpu: [], memory: [] },
    }
    const row = { namespace: 'a', kind: 'Deployment', name: 'web', containers: [] }
    let workloadsResponse: (params: URLSearchParams) => unknown

    function apiCalls(prefix: string): URLSearchParams[] {
      return (api.api as any).mock.calls
        .map((c: unknown[]) => c[0] as string)
        .filter((p: string) => p.startsWith(prefix))
        .map((p: string) => new URLSearchParams(p.split('?')[1]))
    }
    const workloadCalls = () => apiCalls('/api/policies/p/workloads?')
    const lastWorkloadParams = () => workloadCalls().at(-1)!

    beforeEach(() => {
      workloadsResponse = () => ({
        items: [row],
        total: 1,
        matched: 7,
        pageSize: 50,
        namespaces: ['a', 'b'],
      })
      ;(api.api as any).mockReset()
      ;(api.api as any).mockImplementation(async (path: string) => {
        if (path.startsWith('/api/policies/p/workloads?'))
          return workloadsResponse(new URLSearchParams(path.split('?')[1]))
        if (path.startsWith('/api/policies/p')) return policyBody
        return {}
      })
    })
    afterEach(() => window.history.replaceState(null, '', '/'))

    async function mountAt(url: string, router?: Router) {
      const r =
        router ??
        createRouter({
          history: createMemoryHistory(),
          routes: [{ path: '/:catchAll(.*)', component: { template: '<div/>' } }],
        })
      await r.push(url)
      await r.isReady()
      const w = mount(PolicyDetailView, {
        props: { name: 'p' },
        global: { plugins: [r], stubs: ['StatusBadge', 'TrendChart'] },
      })
      await flushPromises()
      return { w, r }
    }

    function header(w: VueWrapper, label: string) {
      return w.findAll('th').find(
        (th) =>
          th
            .text()
            .replace(/[\u25B2\u25BC]/, '')
            .trim() === label,
      )!
    }

    it('sorts by name by default', async () => {
      const { w, r } = await mountAt('/policies/p')
      expect(lastWorkloadParams().get('sort')).toBe('name')
      expect(r.currentRoute.value.query.sort).toBeUndefined()
      expect(header(w, 'Name').text()).toContain('\u25B2')
    })

    it('restores namespace, search, page and sort from the query string', async () => {
      const { w } = await mountAt('/policies/p?namespace=b&search=web&page=2&sort=-stalePods')
      const p = lastWorkloadParams()
      expect(p.get('namespace')).toBe('b')
      expect(p.get('search')).toBe('web')
      expect(p.get('page')).toBe('2')
      expect(p.get('sort')).toBe('-stalePods')
      const input = w.find('input[type="text"][placeholder^="Search"]').element as HTMLInputElement
      expect(input.value).toBe('web')
    })

    it('toggles sort through the query string without refetching the policy', async () => {
      const { w, r } = await mountAt('/policies/p')
      const policyFetches = () => apiCalls('/api/policies/p?').length
      const before = policyFetches()
      await header(w, 'Name').trigger('click')
      await flushPromises()
      expect(r.currentRoute.value.query.sort).toBe('-name')
      expect(lastWorkloadParams().get('sort')).toBe('-name')
      await header(w, 'Drift').trigger('click')
      await flushPromises()
      expect(r.currentRoute.value.query.sort).toBe('stalePods')
      expect(policyFetches()).toBe(before)
    })

    it('debounces search into the query string and restarts from page 1', async () => {
      vi.useFakeTimers()
      try {
        const { w, r } = await mountAt('/policies/p?page=3')
        await w.find('input[type="text"][placeholder^="Search"]').setValue('api')
        vi.advanceTimersByTime(300)
        await flushPromises()
        expect(r.currentRoute.value.query).toEqual({ search: 'api' })
        expect(lastWorkloadParams().get('page')).toBe('1')
      } finally {
        vi.useRealTimers()
      }
    })

    it('resets filters but keeps the sort order', async () => {
      const { w, r } = await mountAt('/policies/p?namespace=a&search=web&page=2&sort=kind')
      const reset = w.find('button[data-test="reset-filters"]')
      expect(reset.attributes('disabled')).toBeUndefined()
      await reset.trigger('click')
      await flushPromises()
      expect(r.currentRoute.value.query).toEqual({ sort: 'kind' })
      expect(w.find('button[data-test="reset-filters"]').attributes('disabled')).toBeDefined()
    })

    it('shows the unfiltered count on the Matched Workloads card', async () => {
      const { w } = await mountAt('/policies/p?search=web')
      const card = w.findAll('.stat-card').find((c) => c.text().includes('Matched Workloads'))!
      expect(card.find('.stat-value').text()).toBe('7')
    })

    it('snaps back to the last page when the URL points past the end', async () => {
      workloadsResponse = (params) =>
        params.get('page') === '2'
          ? { items: [row], total: 51, matched: 51, pageSize: 50, namespaces: ['a'] }
          : { items: [], total: 51, matched: 51, pageSize: 50, namespaces: ['a'] }
      const { w, r } = await mountAt('/policies/p?page=9')
      await flushPromises()
      expect(r.currentRoute.value.query).toEqual({ page: '2' })
      expect(w.find('a.row-link').exists()).toBe(true)
    })

    it('keeps the time range in the URL when a list filter changes', async () => {
      const router = createRouter({
        history: createWebHistory(),
        routes: [{ path: '/:catchAll(.*)', component: { template: '<div/>' } }],
      })
      const { w } = await mountAt('/policies/p', router)
      // What useTimeRange does on a range change: rewrite the URL behind the router.
      window.history.replaceState(window.history.state, '', '/policies/p?window=6h')
      await header(w, 'Kind').trigger('click')
      await flushPromises()
      const params = new URLSearchParams(window.location.search)
      expect(params.get('window')).toBe('6h')
      expect(params.get('sort')).toBe('kind')
    })
  })
})
