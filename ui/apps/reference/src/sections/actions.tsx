import { useState } from 'react'
import { MoreHorizontal, Play, Plus, Trash2 } from 'lucide-react'
import { Button, IconButton } from '@brokoli/ui'
import type { Section } from '../reference'

export const actions: Section = {
  title: 'Actions',
  file: 'apps/reference/src/sections/actions.tsx',
  entries: [
    {
      of: ['Button'],
      use: 'Its label says what happens, in the words the rest of the page uses: "Create sync", not "Submit". One primary button for each page or dialog. Danger is for what cannot be undone.',
      states: {
        Variants: () => (
          <>
            <Button variant="primary" icon={<Play size={14} aria-hidden="true" />}>
              Run now
            </Button>
            <Button>Edit</Button>
            <Button variant="ghost">Clear</Button>
            <Button variant="danger" icon={<Trash2 size={14} aria-hidden="true" />}>
              Delete
            </Button>
          </>
        ),
        Sizes: () => (
          <>
            <Button size="sm">Small, in a table or a callout</Button>
            <Button>Medium</Button>
            <Button size="lg">Large, alone on a page</Button>
          </>
        ),
        Working: function Working() {
          const [busy, setBusy] = useState(true)
          return (
            <>
              <Button variant="primary" loading={busy}>
                Create sync
              </Button>
              <Button variant="ghost" onClick={() => setBusy(!busy)}>
                {busy ? 'Finish it' : 'Start again'}
              </Button>
            </>
          )
        },
        Disabled: () => (
          <>
            <Button variant="primary" disabled>
              Create sync
            </Button>
            <span className="bk-muted">Say next to it what is missing.</span>
          </>
        ),
      },
    },
    {
      of: ['IconButton'],
      use: 'For an action everybody knows by its picture, and where a row has no room for words. Its label is read aloud and shown on hover, so it is always given.',
      states: {
        Variants: () => (
          <>
            <IconButton label="More actions">
              <MoreHorizontal size={16} aria-hidden="true" />
            </IconButton>
            <IconButton label="Add a step" variant="secondary">
              <Plus size={16} aria-hidden="true" />
            </IconButton>
            <IconButton label="Delete" variant="danger">
              <Trash2 size={16} aria-hidden="true" />
            </IconButton>
          </>
        ),
        'Active and disabled': () => (
          <>
            <IconButton label="Filter, on" active>
              <MoreHorizontal size={16} aria-hidden="true" />
            </IconButton>
            <IconButton label="Filter, not available" disabled>
              <MoreHorizontal size={16} aria-hidden="true" />
            </IconButton>
          </>
        ),
      },
    },
  ],
}
