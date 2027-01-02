import { useEffect, useState } from 'react'
import { Compass, RefreshCw, TriangleAlert } from 'lucide-react'
import { Brand, Button, Spinner } from './primitives'
import { EmptyState, errorMessage } from './feedback'
import { isStaleBuildError, shouldReloadForNewBuild } from './staleBuild'

export function BootScreen({ label = 'Loading' }: { label?: string }) {
  return (
    <div className="bk-boot" role="status" aria-live="polite">
      <Brand />
      <Spinner />
      <span>{label}</span>
    </div>
  )
}

export function PageLoading({ label = 'Loading' }: { label?: string }) {
  return (
    <div className="bk-page-loading" role="status" aria-live="polite">
      <Spinner />
      <span>{label}</span>
    </div>
  )
}

/** What an address that leads nowhere shows. */
export function NotFound() {
  return (
    <div className="bk-screen">
      <EmptyState
        heading="h1"
        icon={<Compass size={20} aria-hidden="true" />}
        title="There is no page at this address"
        action={
          <a className="bk-button bk-button-primary bk-button-md" href="#/">
            Go to the start page
          </a>
        }
      >
        The link may be old, or the thing it led to has been deleted.
      </EmptyState>
    </div>
  )
}

/**
 * What a route shows when it fails to render, in place of the router's
 * developer screen. A page of an earlier build (the tab was opened before
 * a deploy) reloads once to get the new build; past that, and for any
 * other failure, it says what happened and offers a reload.
 */
export function ErrorScreen({
  error,
  reload = () => window.location.reload(),
}: {
  error: unknown
  reload?: () => void
}) {
  const stale = isStaleBuildError(error)
  const [reloading] = useState(() => stale && shouldReloadForNewBuild())
  useEffect(() => {
    if (reloading) reload()
  }, [reloading, reload])
  if (reloading) return <BootScreen label="Loading the new version of Brokoli" />
  const action = (
    <Button variant="primary" icon={<RefreshCw size={14} aria-hidden="true" />} onClick={reload}>
      Reload
    </Button>
  )
  return (
    <div className="bk-screen" role="alert">
      {stale ? (
        <EmptyState
          icon={<RefreshCw size={20} aria-hidden="true" />}
          title="Brokoli has been updated"
          action={action}
        >
          This page was opened before the update. Reload to get the new version; nothing you saved
          is lost.
        </EmptyState>
      ) : (
        <EmptyState
          icon={<TriangleAlert size={20} aria-hidden="true" />}
          title="This page could not be shown"
          action={action}
        >
          {describe(error)}
        </EmptyState>
      )}
    </div>
  )
}

// A router's error response ({status, statusText}) or any thrown value.
function describe(error: unknown): string {
  if (error && typeof error === 'object' && 'status' in error && 'statusText' in error) {
    const { status, statusText } = error as { status: unknown; statusText: unknown }
    return `${status} ${statusText}`.trim()
  }
  return errorMessage(error) || 'Something went wrong.'
}
