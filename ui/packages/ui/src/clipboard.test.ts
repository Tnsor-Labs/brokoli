// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { copyText } from './clipboard'

const clipboard = (value: unknown) =>
  Object.defineProperty(navigator, 'clipboard', { value, configurable: true })

describe('copyText', () => {
  beforeEach(() => {
    document.body.innerHTML = '<div role="dialog"><button>Copy</button></div>'
    document.querySelector('button')!.focus()
  })
  afterEach(() => clipboard(undefined))

  it('uses the clipboard of the browser', async () => {
    const writeText = vi.fn(async () => {})
    clipboard({ writeText })
    await copyText('the token')
    expect(writeText).toHaveBeenCalledWith('the token')
  })

  it('copies on a server without https, where the browser has no clipboard', async () => {
    let copied = ''
    document.execCommand = () => {
      const field = document.activeElement as HTMLTextAreaElement
      if (field.closest('[role="dialog"]')) copied = field.value
      return true
    }
    await copyText('the token')
    expect(copied).toBe('the token')
    expect(document.querySelector('textarea')).toBeNull()
    expect(document.activeElement).toBe(document.querySelector('button'))
  })

  it('says so when the browser refuses', async () => {
    document.execCommand = () => false
    await expect(copyText('the token')).rejects.toThrow('copy it by hand')
    expect(document.querySelector('textarea')).toBeNull()
  })
})
