import { describe, it, expect } from 'vitest'
import { maintenanceLabel } from './maintenance'

describe('maintenanceLabel', () => {
  it('says what is allowed now and when that changes, on the clock of the windows', () => {
    expect(
      maintenanceLabel({
        allowed: 'IncreaseInPlace',
        changesAt: '2027-01-04T22:00:00+09:00',
        changesTo: 'Everything',
        timeZone: 'Asia/Tokyo',
      }),
    ).toBe(
      'in-place increases that restart no container now, everything from 2027-01-04 22:00 (Asia/Tokyo)',
    )
  })

  it('says only what is allowed when it never changes', () => {
    expect(maintenanceLabel({ allowed: 'ResizeInPlace', timeZone: 'UTC' })).toBe(
      'in-place resizes that restart no container now',
    )
  })

  it('reads a policy without windows as unrestricted', () => {
    expect(maintenanceLabel(undefined)).toBe('at any time')
  })

  it('says why nothing is applied when the windows cannot be read', () => {
    expect(
      maintenanceLabel({ allowed: 'Nothing', timeZone: 'Europe/Atlantis', error: 'unknown zone' }),
    ).toBe('nothing is applied: unknown zone')
  })
})
