import type { Section } from '../reference'

const names = (prefix: string, list: string) => list.split(' ').map((n) => `--bk-${prefix}-${n}`)

function Colors({ of }: { of: string[] }) {
  return (
    <ul className="rf-swatches">
      {of.map((name) => (
        <li key={name}>
          <i style={{ background: `var(${name})` }} />
          <code>{name}</code>
        </li>
      ))}
    </ul>
  )
}

const SIZES = ['2xl', 'xl', 'lg', 'md', 'base', 'sm', 'xs']

export const foundations: Section = {
  title: 'Foundations',
  file: 'packages/theme/tokens.css',
  entries: [
    {
      of: [],
      use: 'Every color comes from a token. A stylesheet with a literal color fails the check, and a text color that is hard to read on one of the surfaces fails a test.',
      states: {
        Surfaces: () => (
          <Colors
            of={names(
              'color',
              'canvas canvas-subtle surface surface-raised surface-overlay hover border border-strong field',
            )}
          />
        ),
        Text: () => (
          <Colors of={names('color', 'text text-secondary text-muted text-subtle accent')} />
        ),
        Status: () => (
          <Colors of={names('color', 'success running warning danger queued cancelled')} />
        ),
        'Kinds of steps': () => (
          <Colors
            of={names(
              'color',
              'tax-source tax-processing tax-output tax-integration tax-migration tax-control',
            )}
          />
        ),
      },
    },
    {
      of: [],
      use: 'DM Sans for everything that is read, IBM Plex Mono for what is typed or compared: names of tables and columns, numbers in a table, code. Nothing is smaller than 12px.',
      states: {
        Sizes: () => (
          <div className="rf-stack">
            {SIZES.map((s) => (
              <span key={s} style={{ fontSize: `var(--bk-text-${s})` }}>
                Every step says what it did <code className="bk-muted">--bk-text-{s}</code>
              </span>
            ))}
          </div>
        ),
        Helpers: () => (
          <div className="rf-stack">
            <span className="bk-muted">bk-muted, for what is said second</span>
            <span className="bk-mono">bk-mono, for public.orders</span>
            <button type="button" className="bk-link">
              bk-link, for an action inside a sentence
            </button>
          </div>
        ),
      },
    },
  ],
}
