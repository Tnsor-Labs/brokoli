import { useState } from 'react'
import { MoreHorizontal, Play, Plus, Trash2 } from 'lucide-react'
import { Button, CopyButton, CopyRow, IconButton, ShownOnce } from '@brokoli/ui'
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
      of: ['CopyButton'],
      use: 'For every text a reader takes elsewhere: a token, an address, a digest. It says "Copied" itself, so no message in the corner, and it works on a server without https too.',
      states: {
        'With words': () => (
          <CopyButton text="https://brokoli.example/hook" label="Copy the address" variant="secondary">
            Copy address
          </CopyButton>
        ),
        'Beside the text': () => (
          <>
            <code>3f1c9a</code>
            <CopyButton text="3f1c9a" label="Copy the digest" />
          </>
        ),
      },
    },
    {
      of: ['CopyRow', 'ShownOnce'],
      use: 'CopyRow is a text in full with its copy button. ShownOnce is for a secret nobody can read again: it says so, says where it goes, and stays until the reader has saved it.',
      states: {
        CopyRow: () => (
          <div className="rf-wide">
            <CopyRow text="https://brokoli.example/api/git/webhook" label="Copy the webhook address" />
          </div>
        ),
        ShownOnce: () => (
          <div className="rf-wide">
            <ShownOnce values={[{ label: 'Pool token', text: 'an-example-of-a-token' }]} onSaved={() => {}}>
              The token is shown only now. Put it on the machine that runs the worker.
            </ShownOnce>
          </div>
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
