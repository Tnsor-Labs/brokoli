import { expect, it } from 'vitest'
import type { DashboardRun } from '@brokoli/api'
import { listedDuration } from './keys'

it('says how long a listed run took or has been going', () => {
  const at = '2027-01-01T10:00:00Z'
  const now = Date.parse('2027-01-01T10:00:07Z')
  const run = (over: Partial<DashboardRun>) =>
    listedDuration(
      {
        pipeline_id: 'p',
        pipeline_name: 'p',
        run_id: 'r',
        status: 'success',
        started_at: at,
        ...over,
      },
      now,
    )
  expect(run({ finished_at: at, duration_ms: 340 })).toBe(340)
  expect(run({ finished_at: at })).toBe(0) // less than a millisecond
  expect(run({ status: 'running' })).toBe(7_000)
  expect(run({ status: 'blocked' })).toBeNull()
  expect(run({ status: 'cancelled', started_at: undefined, finished_at: at })).toBeNull()
})
