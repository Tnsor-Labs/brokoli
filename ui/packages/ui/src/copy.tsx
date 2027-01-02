import { useEffect, useRef, useState, type ReactNode } from 'react'
import { Check, Copy } from 'lucide-react'
import { useToast } from './feedback'
import { Button, IconButton } from './primitives'

/** Puts a text on the clipboard. Browsers offer navigator.clipboard only over https and on localhost, so a server on plain http needs the older way. */
export async function copyText(text: string): Promise<void> {
  if (navigator.clipboard) return navigator.clipboard.writeText(text)
  const field = document.createElement('textarea')
  field.value = text
  field.style.position = 'fixed'
  field.style.opacity = '0'
  const before = document.activeElement
  // Inside an open dialog, because a dialog takes the focus back from anything outside it.
  ;(before?.closest('dialog, [role="dialog"]') ?? document.body).append(field)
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

/** Copies a text and says so on the button itself. With children it is a button with words, without them an icon. */
export function CopyButton({
  text,
  label,
  children,
  size = 'sm',
  variant = 'ghost',
  disabled,
  className,
}: {
  /** The text, or how to make it when that is work. */
  text: string | (() => string)
  /** What is copied: "Copy the address". */
  label: string
  children?: ReactNode
  size?: 'sm' | 'md'
  variant?: 'ghost' | 'secondary'
  disabled?: boolean
  className?: string
}) {
  const toast = useToast()
  const [copied, setCopied] = useState(false)
  const timer = useRef(0)
  useEffect(() => () => window.clearTimeout(timer.current), [])
  const copy = async () => {
    try {
      await copyText(typeof text === 'string' ? text : text())
      setCopied(true)
      window.clearTimeout(timer.current)
      timer.current = window.setTimeout(() => setCopied(false), 1500)
    } catch (e) {
      toast.error('Could not copy', e)
    }
  }
  const shared = { size, variant, disabled, className, onClick: () => void copy() }
  const icon = copied ? (
    <Check size={14} aria-hidden="true" />
  ) : (
    <Copy size={14} aria-hidden="true" />
  )
  if (children)
    return (
      <Button {...shared} icon={icon} aria-label={copied ? 'Copied' : label}>
        {copied ? 'Copied' : children}
      </Button>
    )
  return (
    <IconButton {...shared} label={copied ? 'Copied' : label}>
      {icon}
    </IconButton>
  )
}
