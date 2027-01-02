import type { ConnectionTestResult } from '@brokoli/api'
import { Callout } from '@brokoli/ui'

export function TestResult({ result }: { result: ConnectionTestResult }) {
  return (
    <Callout tone={result.success ? 'success' : 'danger'} title={result.success ? 'Connection works' : 'Connection failed'}>
      {result.success ? result.message || 'The server reached it.' : result.error || result.message || 'The server reported a failure without details.'}
      {result.driver && <span className="ws-muted"> Driver: {result.driver}.</span>}
    </Callout>
  )
}
