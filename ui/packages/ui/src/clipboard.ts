/**
 * Puts a text on the clipboard. Browsers offer navigator.clipboard only over
 * https and on localhost, so a server on plain http needs the older way.
 */
export async function copyText(text: string): Promise<void> {
  if (navigator.clipboard) return navigator.clipboard.writeText(text)
  const field = document.createElement('textarea')
  field.value = text
  field.style.position = 'fixed'
  field.style.opacity = '0'
  const before = document.activeElement
  // Inside an open dialog, because a dialog takes the focus back from anything outside it.
  const place = before?.closest('dialog, [role="dialog"]') ?? document.body
  place.append(field)
  field.focus()
  field.select()
  try {
    if (!document.execCommand('copy'))
      throw new Error('The browser did not allow it. Select the text and copy it by hand.')
  } finally {
    field.remove()
    if (before instanceof HTMLElement) before.focus()
  }
}
