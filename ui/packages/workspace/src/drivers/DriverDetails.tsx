import { useQuery } from '@tanstack/react-query'
import { ExternalLink } from 'lucide-react'
import ReactMarkdown from 'react-markdown'
import { driverApi, type DriverCatalogEntry } from '@brokoli/api'
import { Callout, CopyButton, LoadError, LoadingLines, Modal } from '@brokoli/ui'
import { DriverIcon, DriverState, driverName, usableByText } from './driver'

/** One release of a driver: what it is, who can use it, how it is checked, and its documentation. */
export function DriverDetails({
  driver,
  managed,
  onClose,
}: {
  driver: DriverCatalogEntry
  managed: boolean
  onClose: () => void
}) {
  return (
    <Modal
      title={`${driverName(driver)} ${driver.version}`}
      description={driver.description || 'Native ADBC driver'}
      size="lg"
      onClose={onClose}
    >
      <div className="driver-detail">
        <div className="driver-detail__hero">
          <span className="driver-detail__icon">
            <DriverIcon driver={driver} />
          </span>
          <div>
            <DriverState driver={driver} managed={managed} />
            <p>{usableByText(driver.usable_by)}</p>
          </div>
        </div>
        {driver.advisories?.map((a) => (
          <Callout key={a.id} tone="danger" title={`${a.id}, ${a.severity}`}>
            {a.summary}
            {a.fixed_in ? ` Upgrade to ${a.fixed_in}.` : ''}
          </Callout>
        ))}
        <dl className="ws-facts">
          <dt>Platform</dt>
          <dd>
            {driver.os}/{driver.arch}
          </dd>
          {driver.adbc_version && (
            <>
              <dt>ADBC</dt>
              <dd>{driver.adbc_version}</dd>
            </>
          )}
          {driver.min_brokoli && (
            <>
              <dt>Needs Brokoli</dt>
              <dd>{driver.min_brokoli} or newer</dd>
            </>
          )}
          <dt>Driver ID</dt>
          <dd className="bk-mono">{driver.name}</dd>
          {driver.sha256 && (
            <>
              <dt>Archive SHA-256</dt>
              <dd className="driver-detail__digest">
                <code title={driver.sha256}>{driver.sha256}</code>
                <CopyButton text={driver.sha256} label="Copy the digest" />
              </dd>
            </>
          )}
        </dl>
        {driver.sha256 && (
          <p className="ws-muted">
            The archive is checked against this digest before it is installed. A connection pins the
            installed library's own digest, shown when you choose the driver for it.
          </p>
        )}
        {(driver.homepage || driver.docs_url) && (
          <div className="driver-detail__links">
            {driver.homepage && <Elsewhere href={driver.homepage}>Homepage</Elsewhere>}
            {driver.docs_url && <Elsewhere href={driver.docs_url}>Documentation</Elsewhere>}
          </div>
        )}
        {driver.docs_url && <Documentation driver={driver} />}
      </div>
    </Modal>
  )
}

const Elsewhere = ({ href, children }: { href: string; children: string }) => (
  <a href={href} target="_blank" rel="noreferrer">
    {children} <ExternalLink size={13} aria-hidden="true" />
  </a>
)

function Documentation({ driver }: { driver: DriverCatalogEntry }) {
  const docs = useQuery({
    queryKey: ['drivers', 'docs-v2', driver.name, driver.version],
    queryFn: () => driverApi.documentation(driver.name, driver.version),
    staleTime: 5 * 60_000,
  })
  if (docs.isPending) return <LoadingLines label="Loading the documentation" />
  if (docs.isError)
    return <LoadError what="The documentation" error={docs.error} onRetry={docs.refetch} />
  return (
    <section className="driver-detail__docs" aria-label="Documentation">
      <ReactMarkdown>{docs.data}</ReactMarkdown>
    </section>
  )
}
