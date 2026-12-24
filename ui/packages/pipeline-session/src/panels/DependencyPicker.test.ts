import { describe, expect, it } from 'vitest'
import { tidyRule } from './DependencyPicker'

describe('tidyRule', () => {
  it('keeps when_paused for a trigger only', () => {
    expect(tidyRule({ pipeline_id: 'a', mode: 'trigger', when_paused: true })).toEqual({
      pipeline_id: 'a',
      mode: 'trigger',
      when_paused: true,
    })
    expect(tidyRule({ pipeline_id: 'a', mode: 'gate', when_paused: true })).toEqual({
      pipeline_id: 'a',
      mode: 'gate',
    })
    expect(tidyRule({ pipeline_id: 'a', when_paused: false, within_seconds: undefined })).toEqual({
      pipeline_id: 'a',
    })
  })
})
