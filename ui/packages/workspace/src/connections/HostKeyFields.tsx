import type { Connection } from '@brokoli/api'
import { Checkbox, Field, Input } from '@brokoli/ui'
import type { Draft } from './draft'

/** Which SFTP server is the right one. */
export function HostKeyFields({ draft, saved, onChange }: { draft: Draft; saved?: Connection; onChange: (patch: Partial<Draft>) => void }) {
  return (
    <>
      {!draft.skip_host_key_check && (
        <Field
          label="Host key"
          hint={
            draft.host_key.trim()
              ? 'The server must present this key. Brokoli does not connect when it presents another.'
              : `Empty for now? The test shows which key the server presents.${saved?.extra_ref ? ' It may still be in the stored settings, where older versions kept it.' : ''}`
          }
        >
          <Input name="host_key" mono value={draft.host_key} placeholder="SHA256:..." onChange={(e) => onChange({ host_key: e.target.value })} />
        </Field>
      )}
      <Checkbox
        name="skip_host_key_check"
        label="Do not check the host key"
        description="Accepts any server that answers. Only for test servers whose key keeps changing."
        checked={draft.skip_host_key_check}
        onChange={(e) => onChange({ skip_host_key_check: e.target.checked })}
      />
    </>
  )
}
