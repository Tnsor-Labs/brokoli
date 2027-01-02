import { Cpu, Plane } from 'lucide-react'
import type { DriverCatalogEntry } from '@brokoli/api'
import { Badge, type Tone } from '@brokoli/ui'

const CONNECTION_TYPES: Record<string, string> = {
  flightsql: 'Flight SQL',
  postgres: 'PostgreSQL',
  sqlite: 'SQLite',
  mysql: 'MySQL',
  clickhouse: 'ClickHouse',
}

/**
 * Which connection types can read through a driver. The server decides
 * (usable_by); a driver it maps to none installs and loads, but no connection
 * can be pinned to it yet, so the page says so instead of offering an install
 * that would do nothing.
 */
export function usableByText(usableBy?: string[]) {
  if (!usableBy?.length) return 'Not yet usable by any connection'
  return `Used by ${usableBy.map((t) => CONNECTION_TYPES[t] ?? t).join(', ')} connections`
}

export const driverName = (d: DriverCatalogEntry) => d.display_name ?? d.name

export function DriverIcon({ driver }: { driver: DriverCatalogEntry }) {
  if (driver.icon_url)
    return (
      <img className={`driver-icon driver-icon--${driver.name}`} src={driver.icon_url} alt="" />
    )
  return driver.icon === 'flight' ? (
    <Plane size={16} aria-hidden="true" />
  ) : (
    <Cpu size={16} aria-hidden="true" />
  )
}

const LIFECYCLE: Record<
  NonNullable<DriverCatalogEntry['lifecycle']>,
  { tone: Tone; label: string }
> = {
  supported: { tone: 'success', label: 'Supported' },
  experimental: { tone: 'warning', label: 'Experimental' },
  deprecated: { tone: 'warning', label: 'Deprecated' },
  revoked: { tone: 'danger', label: 'Revoked' },
}

/** Where a release stands. On a managed deployment the platform provides it, which is all there is to know. */
export function DriverState({
  driver,
  managed,
}: {
  driver: DriverCatalogEntry
  managed?: boolean
}) {
  const at = driver.lifecycle && LIFECYCLE[driver.lifecycle]
  return (
    <div className="ws-chips">
      {at && (!managed || at.tone !== 'success') && <Badge tone={at.tone}>{at.label}</Badge>}
      {managed ? (
        <Badge tone="success">Provided</Badge>
      ) : (
        driver.installed && <Badge tone="success">Installed</Badge>
      )}
      {driver.license && <Badge tone="neutral">{driver.license}</Badge>}
      {driver.advisories?.map((a) => (
        <Badge key={a.id} tone="danger" title={a.summary}>
          {a.id}
        </Badge>
      ))}
    </div>
  )
}
