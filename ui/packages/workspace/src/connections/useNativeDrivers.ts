import { useQuery } from '@tanstack/react-query'
import { driverApi, type Connection } from '@brokoli/api'
import { driverIdentityKey, type Draft } from './draft'

/**
 * The installed ADBC drivers that can serve this type. The server decides
 * that (usable_by), with the same mapping it checks a pinned driver against.
 * Flight SQL has no other driver, so it always needs one.
 */
export function useNativeDrivers(draft: Draft, saved?: Connection) {
  const installed = useQuery({
    queryKey: ['drivers', 'installed'],
    queryFn: driverApi.installed,
    enabled: Boolean(draft.type),
    retry: false,
    refetchOnWindowFocus: false,
  })
  const drivers = (installed.data?.drivers ?? []).filter((d) =>
    (d.usable_by ?? []).includes(draft.type),
  )
  const required = draft.type === 'flightsql'
  const wanted = required || draft.use_native_driver
  const selected = drivers.find((d) => driverIdentityKey(d) === draft.driver_identity)
  return {
    drivers,
    required,
    wanted,
    selected: wanted ? selected : undefined,
    offered: required || drivers.length > 0 || Boolean(saved?.driver_identity),
    loading: installed.isPending,
    /** The drivers are the platform's, on its workers, not this server's. */
    managed: Boolean(installed.data?.managed),
    saveBlocked: wanted && (installed.isPending || !selected),
    // A test runs here, so this server has to be able to load the driver. A
    // save does not need that: another worker may run the connection.
    testBlocked: wanted && installed.data?.native_worker_enabled === false,
  }
}
