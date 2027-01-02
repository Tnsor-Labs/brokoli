import { useState } from 'react'
import { AppShell, Button, Eyebrow, NavSection, Page, PageHeader, Tabs } from '@brokoli/ui'
import type { Section } from '../reference'

export const layout: Section = {
  title: 'Layout',
  file: 'apps/reference/src/sections/layout.tsx',
  entries: [
    {
      of: ['Page', 'PageHeader', 'Eyebrow'],
      use: 'Every page is a Page with one PageHeader: what it is, one sentence on what it is for, and its main action. Below it comes the content, never a second title.',
      states: {
        Page: () => (
          <Page>
            <PageHeader
              title="Syncs"
              description="Tables that are copied from one database to another, and kept current."
              actions={<Button variant="primary">New sync</Button>}
            />
          </Page>
        ),
        Eyebrow: () => <Eyebrow>Observe</Eyebrow>,
      },
    },
    {
      of: ['Tabs'],
      use: 'The parts of one thing. The open tab is in the address, so a link and the back button work.',
      states: {
        Tabs: function Parts() {
          const [tab, setTab] = useState('runs')
          return (
            <Tabs
              label="Parts of the pipeline"
              value={tab}
              onChange={setTab}
              items={[
                { id: 'runs', label: 'Runs', count: 18 },
                { id: 'versions', label: 'Versions' },
                { id: 'settings', label: 'Settings', disabled: true },
              ]}
            />
          )
        },
      },
    },
    {
      of: ['AppShell', 'NavSection'],
      use: 'The frame of an application: the menu on the left, which folds to its icons, and the page. An application makes it once.',
      states: {
        Shell: () => (
          <div className="rf-shell">
            <AppShell
              sidebar={
                <NavSection label="Observe">
                  <span className="bk-muted">Items of the menu</span>
                </NavSection>
              }
            >
              <Page>The page</Page>
            </AppShell>
          </div>
        ),
      },
    },
  ],
}
