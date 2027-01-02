import { describe, expect, it } from 'vitest'
import type { PipelineEdge, PipelineNode, Run } from '@brokoli/api'
import { formatDateTime } from '@brokoli/ui'
import {
  canRerunStatus,
  chronicleDetail,
  chronicleLabel,
  descendantClosure,
  failedStep,
  noticeLabel,
  splitError,
  stepsInOrder,
  triggeredByLabel,
  usualDuration,
  waitLabel,
} from './model'

const edges = (...pairs: [string, string][]): PipelineEdge[] =>
  pairs.map(([from, to]) => ({ from, to }))
const set = (...ids: string[]) => new Set(ids)

describe('descendantClosure', () => {
  it('includes the chosen node and everything downstream of it', () => {
    const e = edges(['a', 'b'], ['b', 'c'], ['c', 'd'])
    expect([...descendantClosure('b', e, set('a', 'b', 'c', 'd'))].sort()).toEqual(['b', 'c', 'd'])
  })

  it('returns just the node when it is a leaf', () => {
    const e = edges(['a', 'b'], ['b', 'c'])
    expect([...descendantClosure('c', e, set('a', 'b', 'c'))]).toEqual(['c'])
  })

  it('counts a diamond once', () => {
    const e = edges(['a', 'b'], ['a', 'c'], ['b', 'd'], ['c', 'd'])
    expect(descendantClosure('a', e, set('a', 'b', 'c', 'd')).size).toBe(4)
  })

  it('terminates on a cycle and a self edge', () => {
    const e = edges(['a', 'b'], ['b', 'a'], ['c', 'c'])
    expect([...descendantClosure('a', e, set('a', 'b', 'c')).values()].sort()).toEqual(['a', 'b'])
  })

  it('skips an edge whose endpoint is not in the node set', () => {
    // A dangling edge left by an edit must not pull in a node that no longer exists.
    const e = edges(['a', 'b'], ['b', 'gone'])
    expect([...descendantClosure('a', e, set('a', 'b')).values()].sort()).toEqual(['a', 'b'])
  })
})

describe('canRerunStatus', () => {
  it('accepts settled runs', () => {
    for (const s of ['success', 'failed', 'cancelled', 'SUCCESS'])
      expect(canRerunStatus(s)).toBe(true)
  })
  it('refuses in-flight or never-executed runs', () => {
    for (const s of ['running', 'pending', 'waiting', 'blocked', 'skipped', '', null, undefined])
      expect(canRerunStatus(s)).toBe(false)
  })
})

describe('waitLabel', () => {
  const at = '2026-12-27T10:00:00Z'
  it('says what a step waits for, when it looks again and when it gives up', () => {
    const label = waitLabel({
      node_id: 'job',
      condition: 'time',
      message: 'job 7 is queued',
      next_look_at: at,
      gives_up_at: at,
    })
    expect(label).toBe(
      `waits: job 7 is queued. Looks again at ${formatDateTime(at)}, gives up at ${formatDateTime(at)}.`,
    )
  })
  it('counts the items of a group and names a known condition', () => {
    expect(waitLabel({ node_id: 'each', condition: 'child_run', items: 2, gives_up_at: at })).toBe(
      `waits for the pipeline it called (2 items). Gives up at ${formatDateTime(at)}.`,
    )
  })
})

describe('waitLabel of a run that waits for its turn', () => {
  it('has no end to speak of', () => {
    expect(waitLabel({ node_id: '', condition: 'turn', run_id: 'r1' })).toBe(
      'waits for the runs before it to end.',
    )
  })
})

describe('triggeredByLabel', () => {
  it('names an agent, and the person it acted for', () => {
    expect(triggeredByLabel({ kind: 'agent', user_name: 'triage-bot', on_behalf_of: 'Ada' })).toBe(
      'agent triage-bot, for Ada',
    )
    expect(triggeredByLabel({ kind: 'agent', user_name: 'triage-bot' })).toBe('agent triage-bot')
    expect(triggeredByLabel({ kind: 'agent' })).toBe('an agent')
    expect(triggeredByLabel({ kind: 'user', user_name: 'Ada' })).toBe('Ada')
  })
})

describe('noticeLabel', () => {
  it('says where telling the agent stands', () => {
    expect(noticeLabel({ status: 'delivered' })).toBe('told')
    expect(noticeLabel({ status: 'pending' })).toBe('being told')
    expect(noticeLabel({ status: 'failed' })).toBe('could not be reached')
    expect(noticeLabel({ status: 'expired' })).toBe('did not read it in time')
  })
  it('gives the reason a delivery was skipped', () => {
    expect(noticeLabel({ status: 'skipped', reason: 'the trigger is disabled' })).toBe(
      'not told: the trigger is disabled',
    )
    expect(noticeLabel({ status: 'skipped' })).toBe('not told')
  })
})

describe('a run and its steps', () => {
  const at = (s: number) => new Date(Date.UTC(2027, 0, 2, 3, 0, s)).toISOString()
  const step = (node_id: string, status: string, s: number) => ({
    id: node_id,
    node_id,
    status,
    started_at: at(s),
  })
  const run = (status: string, seconds: number, ...node_runs: unknown[]) =>
    ({ status, started_at: at(0), finished_at: at(seconds), node_runs }) as unknown as Run

  it('lists the steps as they started, then those that did not, also when the pipeline lost one', () => {
    const nodes = ['never', 'second', 'first'].map((id) => ({
      id,
      name: `The ${id}`,
    })) as PipelineNode[]
    const names = stepsInOrder(
      run(
        'failed',
        9,
        step('second', 'success', 2),
        step('removed', 'success', 3),
        step('first', 'success', 1),
      ),
      nodes,
    ).map((s) => s.name)
    expect(names).toEqual(['The first', 'The second', 'removed', 'The never'])
  })

  it('blames the step that failed first, and nobody when the run was cancelled', () => {
    const steps = [
      step('late', 'failed', 5),
      step('early', 'failed', 2),
      step('fine', 'success', 1),
    ]
    expect(failedStep(run('failed', 9, ...steps))?.node_id).toBe('early')
    expect(failedStep(run('cancelled', 9, ...steps))).toBeUndefined()
  })

  it('takes the run in the middle as the usual one, and only of those that succeeded', () => {
    const good = [4, 50, 5].map((s) => run('success', s))
    expect(usualDuration([...good, run('failed', 1), run('failed', 1)])).toBe(5000)
    expect(usualDuration(good.slice(1))).toBeNull()
  })

  it('splits what an error says from what came with it', () => {
    expect(splitError("\nno column 'x'\nTraceback:\n  line 3\n")).toEqual({
      says: "no column 'x'",
      more: 'Traceback:\n  line 3',
    })
    expect(splitError('refused')).toEqual({ says: 'refused', more: '' })
  })
})

describe('the history of a run', () => {
  it('says what happened in words, and keeps the name of what it does not know', () => {
    expect(chronicleLabel('run.parked')).toBe('Waits for something outside')
    expect(chronicleLabel('run.new_thing')).toBe('run new thing')
  })

  it('adds the reason, the wait, the file or the end, and nothing when there is nothing to add', () => {
    const detail = (event_type: string, payload: Record<string, unknown> | null) =>
      chronicleDetail({ event_type, payload })
    expect(detail('attempt.failed', { error: 'refused\nTraceback' })).toBe('refused')
    expect(detail('retry.scheduled', { backoff_ms: 2000 })).toMatch(/^in 2/)
    expect(detail('run.file_read', { file: { path: 'orders.csv' } })).toBe('orders.csv')
    expect(detail('run.terminal', { status: 'success' })).toBe('Succeeded')
    expect(detail('attempt.started', null)).toBe('')
  })
})
