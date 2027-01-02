import { useState, type ReactNode } from 'react'
import { Copy, Pause, Trash2 } from 'lucide-react'
import {
  Button,
  ConfirmDialog,
  ContextMenu,
  Drawer,
  Field,
  Input,
  Menu,
  Modal,
  type MenuItem,
} from '@brokoli/ui'
import type { Section } from '../reference'

function Opens({ label, children }: { label: string; children: (close: () => void) => ReactNode }) {
  const [open, setOpen] = useState(false)
  return (
    <>
      <Button onClick={() => setOpen(true)}>{label}</Button>
      {open && children(() => setOpen(false))}
    </>
  )
}

const ITEMS: MenuItem[] = [
  {
    id: 'copy',
    label: 'Duplicate',
    icon: <Copy size={14} aria-hidden="true" />,
    onSelect: () => {},
    hint: 'D',
  },
  {
    id: 'pause',
    label: 'Pause',
    icon: <Pause size={14} aria-hidden="true" />,
    onSelect: () => {},
    disabled: true,
  },
  'separator',
  {
    id: 'delete',
    label: 'Delete',
    icon: <Trash2 size={14} aria-hidden="true" />,
    onSelect: () => {},
    tone: 'danger',
  },
]

const wait = (ms: number) => new Promise((done) => setTimeout(done, ms))

export const overlays: Section = {
  title: 'Overlays',
  file: 'apps/reference/src/sections/overlays.tsx',
  entries: [
    {
      of: ['Drawer'],
      use: 'Details of one thing on the page, while the page stays where it is. Long content is fine.',
      states: {
        Open: () => (
          <Opens label="Open a drawer">
            {(close) => (
              <Drawer
                title="Table orders failed"
                description="orders, 5 minutes ago"
                onClose={close}
                footer={<Button variant="primary">Open the run</Button>}
              >
                The source table was not found.
              </Drawer>
            )}
          </Opens>
        ),
      },
    },
    {
      of: ['Modal'],
      use: 'A short task that has to be finished or left. What needs more than a few fields is a page of its own.',
      states: {
        Open: () => (
          <Opens label="Open a dialog">
            {(close) => (
              <Modal
                title="New variable"
                onClose={close}
                size="sm"
                footer={
                  <>
                    <Button onClick={close}>Cancel</Button>
                    <Button variant="primary" onClick={close}>
                      Create variable
                    </Button>
                  </>
                }
              >
                <Field label="Name">
                  <Input mono placeholder="REPORT_DAY" />
                </Field>
              </Modal>
            )}
          </Opens>
        ),
      },
    },
    {
      of: ['ConfirmDialog'],
      use: 'Before something that cannot be undone. It says what is lost, and its button names the action. It waits for the server and shows an error in place. What can be undone needs no question.',
      states: {
        'With a question': () => (
          <Opens label="Delete a sync">
            {(close) => (
              <ConfirmDialog
                title="Delete this sync?"
                confirmLabel="Delete sync"
                tone="danger"
                onCancel={close}
                onConfirm={() => wait(700).then(close)}
              >
                Its runs are deleted too. The copied tables stay.
              </ConfirmDialog>
            )}
          </Opens>
        ),
        'That fails': () => (
          <Opens label="Delete, and the server says no">
            {(close) => (
              <ConfirmDialog
                title="Delete this connection?"
                confirmLabel="Delete connection"
                tone="danger"
                onCancel={close}
                onConfirm={async () => {
                  await wait(500)
                  throw new Error('3 pipelines use it.')
                }}
              />
            )}
          </Opens>
        ),
      },
    },
    {
      of: ['Menu', 'ContextMenu'],
      use: 'Actions that are not needed each time. What destroys comes last, behind a separator. The same items open with a right click where that is expected, as on the canvas.',
      states: {
        Menu: () => <Menu items={ITEMS} label="More actions" />,
        'Right click': function RightClick() {
          const [at, setAt] = useState<{ x: number; y: number } | null>(null)
          return (
            <div
              className="rf-canvas"
              onContextMenu={(e) => {
                e.preventDefault()
                setAt({ x: e.clientX, y: e.clientY })
              }}
            >
              Right click here
              {at && <ContextMenu items={ITEMS} label="Step" at={at} onClose={() => setAt(null)} />}
            </div>
          )
        },
      },
    },
  ],
}
