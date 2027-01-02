import { useState, type ReactNode } from 'react'
import { useQuery } from '@tanstack/react-query'
import { connectionApi, type Connection } from '@brokoli/api'
import { Button, Callout, Field, Select, errorMessage } from '@brokoli/ui'
import { type FormCtx, str } from './form'

export function useConnections() {
  return useQuery({ queryKey: ['connections'], queryFn: connectionApi.list, staleTime: 30_000 })
}

/*
 * Picks a saved connection. Only types that actually work for the node are
 * offered (for databases, the ones the engine can build a URI for). A
 * stored id that no longer exists is shown as missing rather than quietly
 * rendered as "manual".
 */
export function ConnectionField({
  ctx,
  idKey = 'conn_id',
  uriKey,
  types,
  label = 'Connection',
  noneLabel,
  hint,
}: {
  ctx: FormCtx
  idKey?: string
  uriKey?: string
  types: string[]
  label?: string
  noneLabel: string
  hint?: ReactNode
}) {
  const connections = useConnections()
  const value = str(ctx.get(idKey))
  const usable = (connections.data ?? []).filter((c: Connection) => types.includes(c.type))
  const missing = value && connections.isSuccess && !usable.some((c) => c.conn_id === value)
  return (
    <Field
      label={label}
      hint={
        connections.isError
          ? `Connections could not be loaded: ${errorMessage(connections.error)}`
          : (hint ??
            (connections.isSuccess && !usable.length
              ? `No saved ${types.join(' or ')} connections yet.`
              : undefined))
      }
      error={
        missing ? `The connection "${value}" does not exist or is not a supported type.` : undefined
      }
    >
      <Select
        value={value}
        onChange={(e) => {
          const next = e.target.value
          ctx.set({ [idKey]: next, ...(uriKey && next ? { [uriKey]: undefined } : {}) })
        }}
      >
        <option value="">{noneLabel}</option>
        {missing && <option value={value}>{value} (not found)</option>}
        {usable.map((c) => (
          <option key={c.conn_id} value={c.conn_id}>
            {c.conn_id} · {c.type}
            {c.description ? ` · ${c.description}` : ''}
          </option>
        ))}
      </Select>
    </Field>
  )
}

export function TestConnection({ connId, uri }: { connId?: string; uri?: string }) {
  const [state, setState] = useState<{ busy: boolean; ok?: boolean; message?: string }>({
    busy: false,
  })
  const run = async () => {
    setState({ busy: true })
    try {
      const result = connId
        ? await connectionApi.test(connId)
        : await connectionApi.testUri(uri ?? '')
      setState({
        busy: false,
        ok: result.success,
        message:
          (result.success
            ? `Connected${result.driver ? ` with the ${result.driver} driver` : ''}${result.message ? `: ${result.message}` : ''}`
            : result.error || result.message || 'The server reported a failure without details.') +
          (result.note ? ` ${result.note}` : ''),
      })
    } catch (e) {
      setState({ busy: false, ok: false, message: errorMessage(e) })
    }
  }
  return (
    <div className="ps-test">
      <Button size="sm" onClick={run} loading={state.busy} disabled={!connId && !uri}>
        Test connection
      </Button>
      {state.message && <Callout tone={state.ok ? 'success' : 'danger'}>{state.message}</Callout>}
    </div>
  )
}

export function LegacyKeyNotice({
  ctx,
  name,
  children,
  fix,
}: {
  ctx: FormCtx
  name: string
  children: ReactNode
  fix?: { label: string; patch: Record<string, unknown> }
}) {
  if (ctx.get(name) === undefined) return null
  return (
    <Callout
      tone="warning"
      title={`"${name}" has no effect`}
      action={
        !ctx.readonly && (
          <Button size="sm" onClick={() => ctx.set(fix?.patch ?? { [name]: undefined })}>
            {fix?.label ?? 'Remove it'}
          </Button>
        )
      }
    >
      {children}
    </Callout>
  )
}
