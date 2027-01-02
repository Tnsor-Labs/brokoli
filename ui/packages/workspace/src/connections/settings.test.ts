import { describe, expect, it } from 'vitest'
import { DRIVER_OPTIONS } from './catalog'
import { SETTINGS, mergedSettings, settingProblems } from './settings'

describe('settings', () => {
  it('offers only driver options that the server passes on', () => {
    for (const [type, fields] of Object.entries(SETTINGS))
      if (DRIVER_OPTIONS[type])
        for (const f of fields) expect(DRIVER_OPTIONS[type], `${type} ${f.key}`).toContain(f.key)
  })

  it('puts the fields on top of the JSON and leaves out what is empty', () => {
    expect(
      mergedSettings(
        's3',
        { bucket: ' b ', endpoint: '', use_path_style: 'true' },
        '{"bucket":"old","endpoint":"http://e","session_token":"t"}',
      ),
    ).toEqual({
      bucket: 'b',
      endpoint: 'http://e',
      session_token: 't',
      use_path_style: true,
    })
  })

  it('does not take the settings of another type along', () => {
    expect(mergedSettings('postgres', { bucket: 'b', sslmode: 'require' }, '')).toEqual({
      sslmode: 'require',
    })
  })

  it('says what is missing, and counts what the JSON has', () => {
    expect(Object.keys(settingProblems('s3', {}, ''))).toEqual(['bucket', 'region'])
    expect(settingProblems('s3', { region: 'r' }, '{"bucket":"b"}')).toEqual({})
    expect(
      Object.keys(settingProblems('s3', { bucket: 'b', region: 'r', access_key: 'a' }, '')),
    ).toEqual(['secret_key'])
    expect(
      Object.keys(settingProblems('s3', { bucket: 'b', region: 'r', secret_key: 's' }, '')),
    ).toEqual(['access_key'])
    expect(settingProblems('postgres', {}, '')).toEqual({})
  })

  it('wants one way to sign in to Azure', () => {
    const at = { account: 'a', container: 'c' }
    expect(Object.keys(settingProblems('azure_blob', at, ''))).toEqual(['key'])
    expect(
      Object.keys(settingProblems('azure_blob', { ...at, key: 'k', sas_token: 's' }, '')),
    ).toEqual(['sas_token'])
    expect(settingProblems('azure_blob', { ...at, sas_token: 's' }, '')).toEqual({})
  })
})
