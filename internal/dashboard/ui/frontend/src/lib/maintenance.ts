import type { MaintenanceAllowed, MaintenanceStatus } from './api'

const allowed: Record<MaintenanceAllowed, string> = {
  Everything: 'everything',
  ResizeInPlace: 'in-place resizes that restart no container',
  IncreaseInPlace: 'in-place increases that restart no container',
  Nothing: 'nothing',
}

/** What the policy's maintenance windows allow now, and when that changes. */
export function maintenanceLabel(status: MaintenanceStatus | undefined): string {
  if (!status) return 'at any time'
  if (status.error) return `nothing is applied: ${status.error}`
  const now = `${allowed[status.allowed]} now`
  if (!status.changesAt || !status.changesTo) return now
  // The backend wrote the instant on the windows' own clock: read as it is,
  // not converted to the browser's.
  const at = status.changesAt.slice(0, 16).replace('T', ' ')
  return `${now}, ${allowed[status.changesTo]} from ${at} (${status.timeZone})`
}
