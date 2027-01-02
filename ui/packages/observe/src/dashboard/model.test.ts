import { describe, expect, it } from 'vitest'
import type { DashboardRun, DeadLetter } from '@brokoli/api'
import { finishedRate, groupDeadLetters, groupRecent } from './model'

const run = (pipeline_id: string, run_id: string, status = 'success'): DashboardRun => ({
  pipeline_id,
  pipeline_name: pipeline_id,
  run_id,
  status,
})

describe('finishedRate', () => {
  it('is null when nothing finished, not 100', () => {
    expect(finishedRate(0, 0)).toBeNull()
  })
  it('never rounds a failure up to 100', () => {
    expect(finishedRate(999, 1)).toBe(99)
  })
  it('is exact at the ends', () => {
    expect(finishedRate(5, 0)).toBe(100)
    expect(finishedRate(0, 3)).toBe(0)
  })
})

describe('groupRecent', () => {
  it('groups all runs of a pipeline, not only consecutive ones, and counts hidden pipelines', () => {
    const { groups, hidden } = groupRecent(
      [run('a', '1'), run('b', '2'), run('a', '3'), run('c', '4')],
      2,
    )
    expect(groups.map((g) => [g.pipelineId, g.runs.map((r) => r.run_id)])).toEqual([
      ['a', ['1', '3']],
      ['b', ['2']],
    ])
    expect(hidden).toBe(1)
  })
})

describe('groupDeadLetters', () => {
  const entry = (
    id: string,
    error: string,
    created_at: string,
    node_name = 'load',
  ): DeadLetter => ({
    id,
    pipeline_id: 'p',
    pipeline_name: 'P',
    run_id: 'r',
    error,
    node_id: 'n',
    node_name,
    payload: '',
    created_at,
    resolved: false,
  })
  it('shows more of the error than it groups by', () => {
    const same = 'x'.repeat(95)
    const groups = groupDeadLetters([
      entry('1', `${same} run 1`, '2026-09-01T00:00:00Z'),
      entry('2', `${same} run 2`, '2026-09-02T00:00:00Z'),
    ])
    expect(groups).toHaveLength(1)
    expect(groups[0].error).toBe(`${same} run 1`)
  })
  it('groups by pipeline, node and first error line, newest group first', () => {
    const groups = groupDeadLetters([
      entry('1', 'timeout\nat line 1', '2026-09-01T00:00:00Z'),
      entry('2', 'timeout\nat line 9', '2026-09-03T00:00:00Z'),
      entry('3', 'refused', '2026-09-02T00:00:00Z'),
      entry('4', 'timeout', '2026-09-04T00:00:00Z', 'extract'),
    ])
    expect(groups.map((g) => [g.nodeName, g.error, g.ids])).toEqual([
      ['extract', 'timeout', ['4']],
      ['load', 'timeout', ['1', '2']],
      ['load', 'refused', ['3']],
    ])
    expect(groups[1].newest).toBe('2026-09-03T00:00:00Z')
  })
})
