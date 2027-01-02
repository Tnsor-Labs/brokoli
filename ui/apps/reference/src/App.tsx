import { useState } from 'react'
import { Moon, Sun } from 'lucide-react'
import { Brand, IconButton, SearchInput, ToastProvider, useTheme } from '@brokoli/ui'
import type { Entry } from './reference'
import { SECTIONS } from './sections'
import './reference.css'

/** Every shared component in each of its states, with the rule for when to use it. */
export function App() {
  const { theme, toggle } = useTheme()
  const [query, setQuery] = useState('')
  const wanted = query.trim().toLowerCase()
  const shown = SECTIONS.map((s) => ({
    ...s,
    entries: s.entries.filter((e) =>
      `${s.title} ${e.of.join(' ')} ${e.use}`.toLowerCase().includes(wanted),
    ),
  })).filter((s) => s.entries.length)
  return (
    <ToastProvider>
      <div className="rf">
        <nav className="rf-nav" aria-label="Sections">
          <div className="rf-row">
            <Brand />
            <IconButton
              size="sm"
              label={theme === 'dark' ? 'Light theme' : 'Dark theme'}
              onClick={toggle}
            >
              {theme === 'dark' ? (
                <Sun size={16} aria-hidden="true" />
              ) : (
                <Moon size={16} aria-hidden="true" />
              )}
            </IconButton>
          </div>
          <SearchInput value={query} onChange={setQuery} placeholder="Search components" />
          {shown.map((s) => (
            <a key={s.title} href={`#${s.title}`}>
              {s.title}
            </a>
          ))}
        </nav>
        <main>
          <header>
            <h1>UI reference</h1>
            <p>
              The parts every page of Brokoli is made of. Use one of these before you write a new
              one, and add what is missing here.
            </p>
          </header>
          {shown.map((s) => (
            <section key={s.title} id={s.title} aria-labelledby={`${s.title}-title`}>
              <h2 id={`${s.title}-title`}>{s.title}</h2>
              <code className="bk-muted">{s.file}</code>
              {s.entries.map((e, i) => (
                <Shown key={e.of.join() || i} entry={e} />
              ))}
            </section>
          ))}
          {!shown.length && <p>No component matches "{query}".</p>}
        </main>
      </div>
    </ToastProvider>
  )
}

function Shown({ entry }: { entry: Entry }) {
  return (
    <article className="rf-entry">
      {entry.of.length > 0 && <h3>{entry.of.join(', ')}</h3>}
      <p>{entry.use}</p>
      <dl>
        {Object.entries(entry.states).map(([name, State]) => (
          <div key={name}>
            <dt>{name}</dt>
            <dd>
              <State />
            </dd>
          </div>
        ))}
      </dl>
    </article>
  )
}
