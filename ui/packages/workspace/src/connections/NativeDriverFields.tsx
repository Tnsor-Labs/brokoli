import { Link } from 'react-router-dom'
import { Callout, Checkbox, Field, Select } from '@brokoli/ui'
import { driverIdentityKey, type Draft, type Problems } from './draft'
import type { useNativeDrivers } from './useNativeDrivers'

/** Which installed ADBC driver reads this connection, where one is needed or wanted. */
export function NativeDriverFields({
  draft,
  label,
  native,
  problems,
  onChange,
}: {
  draft: Draft
  label: string
  native: ReturnType<typeof useNativeDrivers>
  problems: Problems
  onChange: (patch: Partial<Draft>) => void
}) {
  return (
    <>
      {!native.required && (
        <Checkbox
          name="use_native_driver"
          label="Use an installed ADBC driver"
          description={`Steps read with this driver instead of the ${label} driver that is built in.`}
          checked={draft.use_native_driver}
          onChange={(e) => onChange({ use_native_driver: e.target.checked, driver_identity: e.target.checked ? draft.driver_identity : '' })}
        />
      )}
      {native.wanted &&
        (native.loading ? (
          <p className="ws-muted">Looking for installed {label} drivers...</p>
        ) : !native.drivers.length ? (
          <Callout tone="warning" title={`No ${label} driver is installed`}>
            {native.managed ? 'Your platform does not provide one, so this connection cannot be saved. ' : 'This connection cannot be saved without one. '}
            <Link to="/drivers">{native.managed ? 'See the drivers it provides' : 'Install one under Drivers'}</Link>.
          </Callout>
        ) : (
          <Field label={`${label} driver`} required error={problems.driver_identity} hint="The connection stays with this build of the driver until you choose another.">
            <Select name="driver_identity" value={draft.driver_identity} onChange={(e) => onChange({ driver_identity: e.target.value })}>
              <option value="">Choose a driver</option>
              {native.drivers.map((d) => (
                <option key={driverIdentityKey(d)} value={driverIdentityKey(d)}>
                  {d.name} {d.version} ({d.library_sha256.slice(0, 12)})
                </option>
              ))}
            </Select>
          </Field>
        ))}
      {draft.type === 'clickhouse' && draft.use_native_driver && (
        <Callout tone="info" title="This driver uses the HTTP port">
          That is 8123, or 8443 when it is encrypted. The built-in driver uses port 9000.
        </Callout>
      )}
    </>
  )
}
