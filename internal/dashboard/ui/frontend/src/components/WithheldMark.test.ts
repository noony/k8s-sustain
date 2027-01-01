import { describe, it, expect } from 'vitest'
import { mount } from '@vue/test-utils'
import WithheldMark from './WithheldMark.vue'

const marks = (withheld?: Record<string, number>) =>
  mount(WithheldMark, { props: { withheld } })
    .findAll('[data-test="withheld"]')
    .map((b) => [b.text(), b.attributes('title')])

describe('WithheldMark', () => {
  it('names each reason a change waits for, and how many pods wait', () => {
    expect(marks({ quota: 3, 'last-ready': 1 })).toEqual([
      ['last Ready pod', '1 pod(s) wait: evicting them would leave the workload with no Ready pod'],
      [
        'no quota room',
        "3 pod(s) wait: the namespace's ResourceQuota has no room for their new resources",
      ],
    ])
  })

  it('names a change that waits for a maintenance window', () => {
    expect(marks({ maintenance: 2 })).toEqual([
      [
        'outside maintenance window',
        "2 pod(s) wait: the policy's maintenance windows do not allow the change now",
      ],
    ])
  })

  it('shows a reason it does not know as it came', () => {
    expect(marks({ other: 1 })).toEqual([['other', '1 pod(s) wait: other']])
  })

  it('shows nothing when no change is withheld', () => {
    expect(marks()).toEqual([])
    expect(marks({ quota: 0 })).toEqual([])
  })
})
