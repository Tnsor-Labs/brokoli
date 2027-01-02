import { useEffect, useId, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent } from 'react'
import { createPortal } from 'react-dom'
import { Search } from 'lucide-react'
import { cx } from '@brokoli/ui'
import { FAMILY_COLOR, paletteGroups } from '../catalog'
import { fits, type Place } from '../operations'
import './panels.css'

const WIDTH = 320
const HEIGHT = 380

const TITLE: Record<Place['kind'], string> = {
  canvas: 'Add a step',
  after: 'Add the next step',
  before: 'Add the step before',
  into: 'Add a step in between',
}

/**
 * The quick list of steps, at the place where one is wanted. Type to search,
 * arrows to choose, Enter to add. It has only the steps that fit there.
 */
export function StepPicker({
  place,
  next,
  hidden,
  onPick,
  onClose,
}: {
  place: Place
  /** What was pressed: the list opens beside it. */
  next: DOMRect
  hidden?: ReadonlySet<string>
  onPick: (type: string) => void
  onClose: () => void
}) {
  const [query, setQuery] = useState('')
  const [active, setActive] = useState(0)
  const box = useRef<HTMLDivElement>(null)
  const input = useRef<HTMLInputElement>(null)
  const list = useId()
  const groups = useMemo(() => paletteGroups(query, hidden, (e) => fits(e, place)), [query, hidden, place])
  const items = groups.flatMap((g) => g.items)
  const chosen = items[Math.min(active, items.length - 1)]

  useLayoutEffect(() => input.current?.focus(), [])
  useEffect(() => {
    document.getElementById(`${list}-${chosen?.type}`)?.scrollIntoView({ block: 'nearest' })
  }, [chosen?.type, list])
  const close = useRef(onClose)
  close.current = onClose
  useEffect(() => {
    const onPointer = (e: PointerEvent) => !box.current?.contains(e.target as Node) && close.current()
    const onResize = () => close.current()
    document.addEventListener('pointerdown', onPointer, true)
    window.addEventListener('resize', onResize)
    return () => {
      document.removeEventListener('pointerdown', onPointer, true)
      window.removeEventListener('resize', onResize)
    }
  }, [])

  const onKeyDown = (e: KeyboardEvent) => {
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      e.preventDefault()
      const by = e.key === 'ArrowDown' ? 1 : -1
      setActive((Math.min(active, items.length - 1) + by + items.length) % Math.max(1, items.length))
    } else if (e.key === 'Enter') {
      e.preventDefault()
      if (chosen) onPick(chosen.type)
    } else if (e.key === 'Escape' || e.key === 'Tab') {
      e.preventDefault()
      e.stopPropagation()
      onClose()
    }
  }

  const right = next.right + 10 + WIDTH <= window.innerWidth - 8
  const left = right ? next.right + 10 : Math.max(8, next.left - 10 - WIDTH)
  const top = Math.max(8, Math.min(next.top - 12, window.innerHeight - HEIGHT - 8))
  return createPortal(
    <div ref={box} className="ps-picker" role="dialog" aria-label={TITLE[place.kind]} style={{ left, top, width: WIDTH, maxHeight: HEIGHT }} onKeyDown={onKeyDown}>
      <label className="ps-picker-search">
        <Search size={15} aria-hidden="true" />
        <input
          ref={input}
          value={query}
          onChange={(e) => (setQuery(e.target.value), setActive(0))}
          placeholder={TITLE[place.kind]}
          role="combobox"
          aria-label="Find a step"
          aria-expanded="true"
          aria-controls={list}
          aria-activedescendant={chosen ? `${list}-${chosen.type}` : undefined}
        />
      </label>
      <div className="ps-picker-list" id={list} role="listbox" aria-label="Steps">
        {groups.map(({ group, items: entries }) => (
          <div key={group} role="group" aria-label={group}>
            <h4>{group}</h4>
            {entries.map((item) => (
              <button
                key={item.type}
                id={`${list}-${item.type}`}
                type="button"
                role="option"
                tabIndex={-1}
                aria-selected={item === chosen}
                className={cx('ps-picker-item', item === chosen && 'is-active')}
                style={{ ['--family' as string]: FAMILY_COLOR[item.family] }}
                onPointerMove={() => item !== chosen && setActive(items.indexOf(item))}
                onClick={() => onPick(item.type)}
              >
                <span className="ps-palette-badge" aria-hidden="true">
                  <item.glyph size={16} strokeWidth={1.75} />
                </span>
                <span className="ps-palette-text">
                  <strong>{item.label}</strong>
                  <small>{item.description}</small>
                </span>
              </button>
            ))}
          </div>
        ))}
        {!items.length && <p className="ps-palette-empty">No step that fits here matches "{query}".</p>}
      </div>
    </div>,
    document.body,
  )
}
