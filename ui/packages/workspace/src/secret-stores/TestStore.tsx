import { useState, type FormEvent } from 'react'
import { FlaskConical } from 'lucide-react'
import { secretStoreApi, type SecretStore, type SecretStoreTestResult } from '@brokoli/api'
import { Button, Callout, Field, Input, Modal, errorMessage } from '@brokoli/ui'

/** Reads one path and reports what it saw, never the value. */
export function TestStore({ store, onClose }: { store: SecretStore; onClose: () => void }) {
  const [path, setPath] = useState('')
  const [version, setVersion] = useState('')
  const [field, setField] = useState('')
  const [busy, setBusy] = useState(false)
  const [result, setResult] = useState<SecretStoreTestResult | null>(null)
  const run = async (e: FormEvent) => {
    e.preventDefault()
    if (!path.trim() || busy) return
    setBusy(true)
    setResult(null)
    try {
      setResult(
        await secretStoreApi.test(store.id, {
          path: path.trim(),
          version: version.trim(),
          field: field.trim(),
        }),
      )
    } catch (err) {
      setResult({ success: false, error: errorMessage(err) })
    } finally {
      setBusy(false)
    }
  }
  return (
    <Modal
      title={`Test ${store.name}`}
      description="Authenticates and reads one secret. The value is never shown."
      size="md"
      onClose={onClose}
      dismissible={!busy}
      footer={
        <>
          <span className="ws-spacer" />
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            Close
          </Button>
          <Button
            variant="primary"
            type="submit"
            form="ws-store-test"
            loading={busy}
            disabled={!path.trim()}
            icon={<FlaskConical size={15} aria-hidden="true" />}
          >
            Read it
          </Button>
        </>
      }
    >
      <form id="ws-store-test" className="ws-form" onSubmit={run} noValidate>
        <Field label="Secret path" required hint="As your secret manager names it.">
          <Input
            mono
            value={path}
            placeholder="prod/warehouse"
            autoFocus
            onChange={(e) => setPath(e.target.value)}
          />
        </Field>
        <div className="ws-row">
          <Field label="Version">
            <Input
              mono
              value={version}
              placeholder="Current"
              onChange={(e) => setVersion(e.target.value)}
            />
          </Field>
          <Field label="Field" hint="Checks the field exists.">
            <Input
              mono
              value={field}
              placeholder="Optional"
              onChange={(e) => setField(e.target.value)}
            />
          </Field>
        </div>
        {result && (
          <Callout
            tone={result.success ? 'success' : 'danger'}
            title={result.success ? 'Read it' : 'Could not read it'}
          >
            {result.success ? (
              <>
                {result.shape === 'map' ? (
                  <>
                    A map of fields: <code>{(result.fields ?? []).join(', ') || 'none'}</code>.
                  </>
                ) : (
                  'A single value.'
                )}
                {result.version && <> Version {result.version}.</>}
              </>
            ) : (
              result.error || 'The server reported a failure without details.'
            )}
          </Callout>
        )}
        {result?.note && <p className="ws-muted">{result.note}</p>}
      </form>
    </Modal>
  )
}
