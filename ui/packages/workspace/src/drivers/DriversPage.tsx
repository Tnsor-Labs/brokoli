import { useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Cpu, RefreshCw, Trash2 } from 'lucide-react'
import { driverApi, type DriverCatalog, type DriverCatalogEntry } from '@brokoli/api'
import { useSession } from '@brokoli/auth'
import {
  Button,
  Callout,
  ConfirmDialog,
  EmptyState,
  IconButton,
  LoadingTable,
  Page,
  PageHeader,
  errorMessage,
  useToast,
} from '@brokoli/ui'
import { DriverDetails } from './DriverDetails'
import { DriverIcon, DriverState, driverName, usableByText } from './driver'
import '../workspace.css'
import './drivers.css'

const keyOf = (d: DriverCatalogEntry) => `${d.name}:${d.version}`

/** Why nobody can install it, whatever they are allowed to do. */
function whyNot(d: DriverCatalogEntry) {
  if (d.lifecycle === 'revoked') return 'Withdrawn, so it cannot be installed'
  if (!d.usable_by?.length) return 'No connection can use it yet'
  if (!d.available) return 'Not offered for this server'
}

const SET_A_CATALOG = (
  <>
    To install drivers here, an operator sets <code>BROKOLI_DRIVER_INDEX</code> to the URL of a
    catalog. There is no default: the catalog decides which native code an install loads, and it is
    not signed yet.
  </>
)

/** Why the list is empty, and what somebody can do about it. */
function NoDrivers({ catalog }: { catalog: DriverCatalog }) {
  const [title, text] = catalog.managed
    ? [
        'No drivers provided',
        'Your platform provides no native drivers. Connections use the standard drivers.',
      ]
    : catalog.configured
      ? [
          'No driver for this server',
          `The catalog has none for ${catalog.platform.os}/${catalog.platform.arch}. Connections use the standard drivers.`,
        ]
      : ['No drivers installed', <>Connections use the standard drivers. {SET_A_CATALOG}</>]
  return (
    <EmptyState icon={<Cpu size={20} aria-hidden="true" />} title={title}>
      {text}
    </EmptyState>
  )
}

export function DriversPage() {
  const session = useSession()
  const toast = useToast()
  const queryClient = useQueryClient()
  const catalog = useQuery({
    queryKey: ['drivers', 'catalog'],
    queryFn: driverApi.catalog,
    retry: false,
    staleTime: 5 * 60_000,
  })
  const [installing, setInstalling] = useState<Set<string>>(new Set())
  const [removing, setRemoving] = useState<DriverCatalogEntry | null>(null)
  const [selected, setSelected] = useState<DriverCatalogEntry | null>(null)
  // Installing a driver changes what every worker on the host loads, for
  // every workspace: it takes drivers.manage, not workspace settings.
  // On a managed deployment the platform decides which drivers exist:
  // the page lists them and offers nothing to install or remove.
  const managed = Boolean(catalog.data?.managed)
  const canManage = session.can('drivers.manage') && !managed

  const refresh = () => queryClient.invalidateQueries({ queryKey: ['drivers', 'catalog'] })
  const install = async (entry: DriverCatalogEntry) => {
    const key = keyOf(entry)
    setInstalling((current) => new Set(current).add(key))
    try {
      const installed = await driverApi.install(entry.name, entry.version)
      toast.success(`Installed ${installed.name} ${installed.version}`)
      await refresh()
    } catch (err) {
      if (errorMessage(err).includes('already installed')) {
        toast.success(`${entry.name} ${entry.version} is already installed`)
        await refresh()
        return
      }
      toast.error(`Could not install ${entry.name}`, err)
    } finally {
      setInstalling((current) => {
        const next = new Set(current)
        next.delete(key)
        return next
      })
    }
  }

  return (
    <Page>
      <PageHeader
        title="Drivers"
        description={
          managed
            ? 'Native ADBC drivers your platform provides. Choose one when you create a connection: its sources then read through that exact build, in an isolated worker process.'
            : 'Native ADBC drivers installed on this server. A Flight SQL, PostgreSQL or SQLite connection can be pinned to one exact build, which its sources then read through in an isolated worker process.'
        }
      />

      <section className="ws-section">
        <header className="ws-section-head">
          <h2>
            {managed
              ? 'Available drivers'
              : catalog.data && !catalog.data.configured
                ? 'Installed drivers'
                : 'Curated catalog'}
          </h2>
          {catalog.data && !managed && (
            <span className="ws-muted">
              {catalog.data.platform.os}/{catalog.data.platform.arch}
            </span>
          )}
          {!managed && (
            <Button
              size="sm"
              variant="ghost"
              loading={catalog.isFetching}
              icon={<RefreshCw size={14} aria-hidden="true" />}
              onClick={() => void catalog.refetch()}
            >
              Refresh
            </Button>
          )}
        </header>
        {catalog.data && !managed && !catalog.data.native_worker_enabled && (
          <Callout tone="warning" title="This server cannot run native drivers">
            This build of Brokoli was compiled without native driver support. Drivers installed here
            can still be pinned by connections, but those connections only run on a worker built
            with native driver support.
          </Callout>
        )}
        {catalog.data &&
          !managed &&
          !catalog.data.configured &&
          catalog.data.drivers.length > 0 && (
            <Callout tone="info" title="No driver catalog configured">
              {SET_A_CATALOG}
            </Callout>
          )}
        {catalog.isPending ? (
          <LoadingTable label="Loading the driver catalog" rows={3} />
        ) : catalog.isError ? (
          <Callout
            tone="warning"
            title="The driver catalog could not be reached"
            action={
              <Button
                size="sm"
                icon={<RefreshCw size={14} aria-hidden="true" />}
                onClick={() => void catalog.refetch()}
              >
                Check again
              </Button>
            }
          >
            {errorMessage(catalog.error)}
          </Callout>
        ) : !catalog.data?.drivers.length ? (
          <div className="ws-empty">
            <NoDrivers catalog={catalog.data} />
          </div>
        ) : (
          <div className="bk-table-wrap">
            <table className="bk-table is-stacking ws-table">
              <thead>
                <tr>
                  <th scope="col">Driver</th>
                  <th scope="col">Version</th>
                  <th scope="col">State</th>
                  <th scope="col">
                    <span className="bk-sr-only">Actions</span>
                  </th>
                </tr>
              </thead>
              <tbody>
                {catalog.data.drivers.map((d) => (
                  <tr key={keyOf(d)}>
                    <td>
                      <div className="ws-name">
                        <span className="ws-type-icon is-other">
                          <DriverIcon driver={d} />
                        </span>
                        <span>
                          <button
                            type="button"
                            className="driver-open"
                            onClick={() => setSelected(d)}
                          >
                            {driverName(d)}
                          </button>
                          <small>{d.description ?? 'Native ADBC driver'}</small>
                          <small className="ws-muted">{usableByText(d.usable_by)}</small>
                        </span>
                      </div>
                    </td>
                    <td className="bk-mono">{d.version}</td>
                    <td>
                      <DriverState driver={d} managed={managed} />
                    </td>
                    <td className="is-actions">
                      <div className="ws-actions">
                        {d.installed && canManage ? (
                          <IconButton
                            size="sm"
                            variant="danger"
                            label={`Remove ${driverName(d)}`}
                            onClick={() => setRemoving(d)}
                          >
                            <Trash2 size={15} aria-hidden="true" />
                          </IconButton>
                        ) : d.installed || managed ? null : canManage && !whyNot(d) ? (
                          <Button
                            size="sm"
                            loading={installing.has(keyOf(d))}
                            onClick={() => void install(d)}
                          >
                            Install
                          </Button>
                        ) : (
                          <span className="ws-muted">
                            {whyNot(d) ?? 'Installing needs the permission drivers.manage'}
                          </span>
                        )}
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>

      {removing && (
        <ConfirmDialog
          title={`Remove ${removing.name}?`}
          tone="danger"
          confirmLabel="Remove driver"
          confirmText={removing.name}
          onCancel={() => setRemoving(null)}
          onConfirm={async () => {
            await driverApi.remove(removing.name, removing.version)
            await refresh()
            toast.success(`Removed ${removing.name}`)
            setRemoving(null)
          }}
        >
          <p>
            Connections pinned to this driver cannot run until this exact version is installed
            again.
          </p>
        </ConfirmDialog>
      )}

      {selected && (
        <DriverDetails driver={selected} managed={managed} onClose={() => setSelected(null)} />
      )}
    </Page>
  )
}
