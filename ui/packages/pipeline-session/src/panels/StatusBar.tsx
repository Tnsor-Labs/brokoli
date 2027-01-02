import { useEffect, useRef, useState } from 'react'
import { AlertTriangle, CircleCheck, CircleDashed, CircleX, Keyboard, X } from 'lucide-react'
import type { PipelineNode } from '@brokoli/api'
import { IconButton, Kbd, cx } from '@brokoli/ui'
import type { Issue } from '../editor/useChecks'

type Level = Issue['level']
const ICON = { error: CircleX, todo: CircleDashed, warning: AlertTriangle }
const NAME: Record<Level, string> = { error: 'Error', todo: 'To set up', warning: 'Warning' }

const SHORTCUTS: [string[], string][] = [
  [['A'], 'Add a step'],
  [['D'], 'Duplicate what is selected'],
  [['Delete'], 'Remove what is selected'],
  [['Ctrl', 'C'], 'Copy steps'],
  [['Ctrl', 'V'], 'Paste steps, also into another pipeline'],
  [['Ctrl', 'A'], 'Select all steps'],
  [['Shift', 'drag'], 'Select the steps in an area'],
  [['Ctrl', 'Z'], 'Undo'],
  [['Ctrl', 'Shift', 'Z'], 'Redo'],
  [['Ctrl', 'S'], 'Save'],
  [['Esc'], 'Clear the selection'],
]

/** Under the canvas: what is wrong with the pipeline, always up to date, and the keyboard. */
export function StatusBar({
  nodes,
  connections,
  issues,
  readonly,
  onSelect,
}: {
  nodes: PipelineNode[]
  connections: number
  issues: ReadonlyMap<string, Issue>
  readonly: boolean
  onSelect: (id: string) => void
}) {
  const [open, setOpen] = useState<'problems' | 'keys' | null>(null)
  const bar = useRef<HTMLDivElement>(null)
  useEffect(() => {
    if (open !== 'keys') return
    const onPointer = (e: PointerEvent) => !bar.current?.contains(e.target as Node) && setOpen(null)
    const onKey = (e: KeyboardEvent) => e.key === 'Escape' && setOpen(null)
    document.addEventListener('pointerdown', onPointer, true)
    document.addEventListener('keydown', onKey)
    return () => {
      document.removeEventListener('pointerdown', onPointer, true)
      document.removeEventListener('keydown', onKey)
    }
  }, [open])

  const found = nodes.flatMap((node) => {
    const issue = issues.get(node.id)
    const line = (level: Level) => (message: string) => ({ node, level, message })
    return issue ? [...issue.errors.map(line(issue.level === 'todo' ? 'todo' : 'error')), ...issue.warnings.map(line('warning'))] : []
  })
  const count = (level: Level) => nodes.filter((n) => issues.get(n.id)?.level === level).length
  const [errors, todo, warnings] = [count('error'), count('todo'), count('warning')]
  const worst: Level | null = errors ? 'error' : todo ? 'todo' : warnings ? 'warning' : null
  const Worst = worst ? ICON[worst] : CircleCheck
  const toggle = (what: 'problems' | 'keys') => setOpen((o) => (o === what ? null : what))
  const showProblems = open === 'problems' && found.length > 0
  return (
    <div className="ps-status" ref={bar}>
      {showProblems && (
        <section className="ps-problems" aria-label="Problems">
          <header>
            <h3>Problems</h3>
            <IconButton size="sm" label="Close problems" onClick={() => setOpen(null)}>
              <X size={14} aria-hidden="true" />
            </IconButton>
          </header>
          <ul>
            {found.map(({ node, message, level }) => {
              const Icon = ICON[level]
              return (
                <li key={`${node.id}:${message}`}>
                  <button type="button" onClick={() => onSelect(node.id)}>
                    <Icon size={14} className={`is-${level}`} aria-label={NAME[level]} />
                    <strong>{node.name}</strong>
                    <span>{message}</span>
                  </button>
                </li>
              )
            })}
          </ul>
        </section>
      )}
      {open === 'keys' && (
        <section className="ps-keys" role="dialog" aria-label="Keyboard">
          <h3>Keyboard</h3>
          <ul>
            {SHORTCUTS.map(([combo, label]) => (
              <li key={label}>
                <span>{label}</span>
                <span>
                  {combo.map((k) => (
                    <Kbd key={k}>{k}</Kbd>
                  ))}
                </span>
              </li>
            ))}
          </ul>
        </section>
      )}
      <div className="ps-status-bar">
        <button
          type="button"
          className={cx('ps-status-problems', worst && `is-${worst}`)}
          aria-expanded={showProblems}
          disabled={!found.length}
          onClick={() => toggle('problems')}
        >
          <Worst size={14} aria-hidden="true" />
          {worst
            ? [
                errors && `${errors} ${errors === 1 ? 'step' : 'steps'} will not run`,
                todo && `${todo} to set up`,
                warnings && `${warnings} worth checking`,
              ]
                .filter(Boolean)
                .join(', ')
            : nodes.length
              ? 'No problems found'
              : 'No steps yet'}
        </button>
        <span className="ps-status-count">
          {nodes.length} {nodes.length === 1 ? 'step' : 'steps'}, {connections} {connections === 1 ? 'connection' : 'connections'}
        </span>
        {!readonly && (
          <button type="button" className="ps-status-keys" aria-expanded={open === 'keys'} onClick={() => toggle('keys')}>
            <Keyboard size={14} aria-hidden="true" /> Keyboard
          </button>
        )}
      </div>
    </div>
  )
}
