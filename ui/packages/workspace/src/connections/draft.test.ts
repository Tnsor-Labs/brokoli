import { describe, expect, it } from 'vitest'
import type { Connection } from '@brokoli/api'
import { connectionBody, draftFrom, draftProblems, driverIdentityKey } from './draft'

const MASK = 'encrypted://********'
const stored = (c: Partial<Connection>) => ({ conn_id: 'c', type: 'postgres', ...c }) as Connection
const shapeOf = () => undefined
const bodyOf = (c: Connection, change = {}) =>
  connectionBody({ ...draftFrom(c), ...change }, c, undefined)

describe('what a save sends', () => {
  it('sends back everything that is stored when nothing changed', () => {
    const c = stored({
      type: 'sftp',
      description: 'd',
      host: 'h',
      port: 2222,
      schema: '/up',
      login: 'u',
      max_concurrent: 3,
      host_key: 'SHA256:x',
      password_ref: MASK,
      extra_ref: MASK,
    })
    expect(bodyOf(c)).toEqual({ ...c, insecure_skip_host_key_check: false })
  })

  it('sends a secret only when one was typed', () => {
    const c = stored({ password_ref: MASK, extra_ref: MASK })
    expect(bodyOf(c)).not.toHaveProperty('password')
    expect(bodyOf(c)).not.toHaveProperty('extra')
    const typed = { password: 'p', extra: ' {"sslmode":"require"} ' }
    expect(bodyOf(c, typed)).not.toHaveProperty('extra')
    expect(bodyOf(c, { ...typed, replace_settings: true })).toMatchObject({
      password: 'p',
      extra: '{"sslmode":"require"}',
    })
    // Entered again with nothing in it: the stored ones go.
    expect(bodyOf(c, { replace_settings: true }).extra).toBe('{}')
  })

  it('does not replace what an operator has set outside', () => {
    const c = stored({ password_ref: 'env://PW', extra_ref: 'vault://kv/x' })
    const body = bodyOf(c, { password: 'p', extra: '{"a":1}' })
    expect(body).toMatchObject({ password_ref: 'env://PW', extra_ref: 'vault://kv/x' })
    expect(body).not.toHaveProperty('password')
    expect(body).not.toHaveProperty('extra')
  })

  it('pins, keeps and frees a driver', () => {
    const pin = { name: 'adbc', version: '1', library_sha256: 'f' }
    const c = stored({ driver_identity: pin })
    expect(
      connectionBody(draftFrom(c), c, { ...pin, usable_by: [] } as never).driver_identity,
    ).toEqual(pin)
    expect(bodyOf(c).driver_identity).toBeNull()
    expect(bodyOf(stored({}))).not.toHaveProperty('driver_identity')
    expect(draftFrom(c).driver_identity).toBe(driverIdentityKey(pin))
  })

  it('forgets the host key when it is not checked', () => {
    const c = stored({ type: 'sftp', host_key: 'SHA256:x' })
    expect(bodyOf(c, { skip_host_key_check: true })).toMatchObject({
      host_key: '',
      insecure_skip_host_key_check: true,
    })
  })
})

describe('what keeps a draft from being saved', () => {
  const problems = (change: object, c?: Connection) =>
    draftProblems({ ...draftFrom(c, 'postgres'), conn_id: 'ok', ...change }, c, shapeOf)

  it('accepts a name alone', () => expect(problems({})).toEqual({}))
  it.each([
    ['conn_id', ''],
    ['conn_id', 'With Space'],
    ['port', '0'],
    ['port', '70000'],
    ['port', 'x'],
    ['max_concurrent', '-1'],
    ['extra', '{'],
    ['extra', '[]'],
    ['extra', 'null'],
  ])('refuses %s %j', (key, value) =>
    expect(Object.keys(problems({ [key]: value }))).toEqual([key]),
  )
  it('wants a password in place of a reference', () => {
    const c = stored({ password_ref: 'secret://s/p' })
    expect(problems({ password_source: 'stored' }, c)).toHaveProperty('password')
    expect(problems({ password_source: 'stored', password: 'x' }, c)).toEqual({})
  })
})
