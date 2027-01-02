import type { NodeStats } from '@brokoli/api'
import { formatDuration } from '@brokoli/ui'
import type { Row, Window } from './fullTimeline'

export type Stat = NonNullable<NodeStats['nodes']>[string]

const stampFmt = new Intl.DateTimeFormat(undefined, {
  hour: '2-digit',
  minute: '2-digit',
  second: '2-digit',
  fractionalSecondDigits: 3,
  hourCycle: 'h23',
})

export const stamp = (ts: string) => {
  const d = new Date(ts)
  return Number.isNaN(d.getTime()) ? ts : stampFmt.format(d)
}

export const pct = (ms: number, total: number) => `${(ms / total) * 100}%`

export const offset = (t: number, win: Window) => `+${formatDuration(Math.max(0, t - win.origin))}`

export const retries = (n: number) => `${n} ${n === 1 ? 'retry' : 'retries'}`

export const lastOf = (row: Row | undefined) => row?.attempts[row.attempts.length - 1]
