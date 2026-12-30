import { describe, expect, it } from 'vitest'
import type { PipelineEdge } from '@brokoli/api'
import { formatDateTime } from '@brokoli/ui'
import {
  canRerunStatus,
  descendantClosure,
  noticeLabel,
  triggeredByLabel,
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
