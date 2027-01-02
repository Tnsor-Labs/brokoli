import { useEffect, useRef, useState, type ReactNode } from 'react'
import { Check, Copy } from 'lucide-react'
import { copyText } from './clipboard'
import { useToast } from './feedback'
import { Button, IconButton } from './primitives'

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

/** A text in full, in its own box, with its copy button: an address, a command, a link. */
export function CopyRow({ text, label }: { text: string; label: string }) {
  return (
    <div className="bk-copy-row">
      <code>{text}</code>
      <CopyButton text={text} label={label} variant="secondary">
        Copy
      </CopyButton>
    </div>
  )
}

/**
 * A secret the server shows only now: what it is, the text with its copy
 * button, and where it goes (the children). It stays until the reader says it
 * is saved, because nobody can read it again.
 */
export function ShownOnce({ values, children, onSaved }: { values: { label: string; text: string }[]; children: ReactNode; onSaved?: () => void }) {
  return (
    <section className="bk-once" role="status">
      {values.map((v) => (
        <div key={v.label}>
          <strong>{v.label}</strong>
          <CopyRow text={v.text} label={`Copy: ${v.label}`} />
        </div>
      ))}
      <p>{children}</p>
      {onSaved && (
        <Button size="sm" variant="ghost" onClick={onSaved}>
          I have saved it
        </Button>
      )}
    </section>
  )
}
