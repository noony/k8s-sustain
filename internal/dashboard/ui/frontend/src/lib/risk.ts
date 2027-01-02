import type { AttentionState, RiskState, WithheldPods } from './api'

export interface RiskStateMeta {
  state: RiskState
  label: string
  cls: string
  workloadsLink: string
}

export interface AttentionStateMeta extends RiskStateMeta {
  state: AttentionState
  /** What puts an identity in the state, in a few words. */
  detail: string
  /** How a count of identities in the state reads when it is not zero. */
  tone: 'danger' | 'warn'
}

// In the backend's precedence (riskStateOf), so lists read most actionable first.
const attention = {
  conflicted: { label: 'Conflicted', detail: 'policies disagree', tone: 'danger' },
  blocked: { label: 'Blocked', detail: 'last apply failed', tone: 'danger' },
  'at-risk': { label: 'At risk', detail: 'OOM in 24h', tone: 'danger' },
  drifted: { label: 'Drifted', detail: 'pods not on rec', tone: 'warn' },
} as const satisfies Record<AttentionState, Pick<AttentionStateMeta, 'label' | 'detail' | 'tone'>>

function derivedFrom<S extends RiskState>(state: S) {
  return { state, cls: `risk-${state}`, workloadsLink: `/workloads?risk=${state}` }
}

export function attentionStateMetaOf(state: AttentionState): AttentionStateMeta {
  return { ...derivedFrom(state), ...attention[state] }
}

export const attentionStateMeta: readonly AttentionStateMeta[] = (
  Object.keys(attention) as AttentionState[]
).map(attentionStateMetaOf)

export const riskStateMeta: readonly RiskStateMeta[] = [
  ...attentionStateMeta,
  { ...derivedFrom('safe'), label: 'Safe' },
]

export function riskStateMetaOf(state: string | undefined): RiskStateMeta | undefined {
  return riskStateMeta.find((m) => m.state === state)
}

export interface WithheldReason {
  reason: string
  /** Why the change waits, in a few words. */
  label: string
  /** The same, as what the pods wait for. */
  detail: string
  pods: number
}

const withholdings: Record<string, Pick<WithheldReason, 'label' | 'detail'>> = {
  'last-ready': {
    label: 'last Ready pod',
    detail: 'evicting them would leave the workload with no Ready pod',
  },
  maintenance: {
    label: 'outside maintenance window',
    detail: "the policy's maintenance windows do not allow the change now",
  },
  quota: {
    label: 'no quota room',
    detail: "the namespace's ResourceQuota has no room for their new resources",
  },
}

/** Why pods still wait for a change the controller chose not to make. */
export function withheldReasons(withheld: WithheldPods | undefined): WithheldReason[] {
  return Object.entries(withheld ?? {})
    .filter(([, pods]) => pods > 0)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([reason, pods]) => ({
      reason,
      pods,
      ...(withholdings[reason] ?? { label: reason, detail: reason }),
    }))
}
