import { Workflow } from 'lucide-react'
import {
  Badge,
  BootScreen,
  Button,
  Callout,
  Dot,
  EmptyState,
  ErrorScreen,
  LoadError,
  NotFound,
  LoadingCanvas,
  LoadingLines,
  LoadingTable,
  PageLoading,
  Skeleton,
  Spinner,
  StatusBadge,
  useToast,
} from '@brokoli/ui'
import type { Section } from '../reference'

export const feedback: Section = {
  title: 'Feedback',
  file: 'apps/reference/src/sections/feedback.tsx',
  entries: [
    {
      of: ['StatusBadge'],
      use: 'The status of a run or a step, in the words of the server. Never write these words by hand: a status has one name and one color everywhere.',
      states: {
        Statuses: () =>
          [
            'success',
            'running',
            'retrying',
            'queued',
            'waiting',
            'skipped',
            'blocked',
            'failed',
            'timeout',
            'cancelled',
          ].map((s) => <StatusBadge key={s} status={s} />),
      },
    },
    {
      of: ['Badge', 'Dot'],
      use: 'A short fact about the thing next to it. The color has to mean something; neutral is the default.',
      states: {
        Tones: () => (
          <>
            <Badge>Draft</Badge>
            <Badge tone="accent">From git</Badge>
            <Badge tone="warning">Not in the source</Badge>
            <Badge tone="danger">Expired</Badge>
          </>
        ),
        Dots: () => (
          <>
            <Dot tone="success" /> Live <Dot tone="running" pulse /> 2 running
          </>
        ),
      },
    },
    {
      of: ['LoadingTable', 'LoadingLines', 'LoadingCanvas', 'Skeleton', 'Spinner', 'PageLoading', 'BootScreen'],
      use: 'What is loading looks like what comes, so nothing jumps: LoadingTable for a table, LoadingLines for text or a list, LoadingCanvas for a drawing of steps, Skeleton for a chart or a tile. A spinner is for a button or a small answer. PageLoading is only for the code of a page that is still on its way.',
      states: {
        'A table': () => (
          <div className="rf-wide">
            <LoadingTable label="Loading connections" columns={[3, 1, 2, 1]} rows={3} />
          </div>
        ),
        'Text or a list': () => (
          <div className="rf-wide">
            <LoadingLines label="Loading the log" rows={4} />
          </div>
        ),
        'A drawing of steps': () => (
          <div className="rf-wide">
            <LoadingCanvas label="Loading the editor" toolbar />
          </div>
        ),
        'A chart': () => (
          <div className="rf-wide">
            <Skeleton height={80} />
          </div>
        ),
        Spinner: () => <Spinner size="sm" />,
        'The code of a page': () => <PageLoading />,
        'The first start': () => <BootScreen />,
      },
    },
    {
      of: ['LoadError'],
      use: 'Takes the place of whatever could not be read. It says what is missing and why, and tries again, unless the reader may not see it. An empty list in its place would be a lie.',
      states: {
        Error: () => (
          <LoadError
            what="The runs"
            error={new Error('The server did not answer.')}
            onRetry={() => {}}
          />
        ),
        'Not allowed': () => (
          <LoadError what="The runs" error={Object.assign(new Error('This needs the permission runs.view.'), { status: 403 })} onRetry={() => {}} />
        ),
      },
    },
    {
      of: ['EmptyState'],
      use: 'There is nothing here yet: what would be here, and the action that makes the first one. When a filter hides everything, say so and offer to clear it.',
      states: {
        'Nothing yet': () => (
          <EmptyState
            icon={<Workflow size={20} aria-hidden="true" />}
            title="No pipelines yet"
            action={<Button variant="primary">New pipeline</Button>}
          >
            A pipeline reads data, changes it and writes it somewhere.
          </EmptyState>
        ),
      },
    },
    {
      of: ['Callout'],
      use: 'Something about this page that someone has to know before going on. It stays until it is no longer true.',
      states: {
        Info: () => (
          <Callout title="This pipeline is managed from git">
            Changes here become a pull request.
          </Callout>
        ),
        Success: () => <Callout tone="success">The connection works.</Callout>,
        Warning: () => (
          <Callout
            tone="warning"
            title="A password is written into this step"
            action={<Button size="sm">Use a secret</Button>}
          >
            Everybody who can open the pipeline can read it.
          </Callout>
        ),
        Danger: () => (
          <Callout tone="danger" title="The pipeline was not saved">
            Someone else changed it at the same time.
          </Callout>
        ),
      },
    },
    {
      of: ['ToastProvider'],
      use: 'Says that something has happened which nobody needs to act on. What someone has to do something about belongs on the page.',
      states: {
        Toasts: function Toasts() {
          const toast = useToast()
          return (
            <>
              <Button onClick={() => toast.success('Sync created', 'It starts with its schedule.')}>
                Success
              </Button>
              <Button
                onClick={() => toast.error('The sync was not saved', 'The server did not answer.')}
              >
                Error
              </Button>
            </>
          )
        },
      },
    },
    {
      of: ['ErrorScreen', 'NotFound'],
      use: 'The last resort of the router: a page that failed to draw, and an address without a page.',
      states: {
        'No page': () => <NotFound />,
        Error: () => (
          <ErrorScreen
            error={new Error('The answer of the server had no steps.')}
            reload={() => {}}
          />
        ),
      },
    },
  ],
}
