import { ConnectionField, TestConnection, TextField, str, type FormCtx } from '../forms/fields'

/* What the steps that talk to a database share. */

/** Connection types the engine can build a database URI for (models/connection.go BuildsURI). */
export const DB_TYPES = [
  'postgres',
  'redshift',
  'mysql',
  'sqlite',
  'mssql',
  'snowflake',
  'oracle',
  'databricks',
  'clickhouse',
]
/** The subset sink_db and migrate can write to: Snowflake and Databricks are read-only (the engine refuses their writes by name). */
const READ_ONLY_DB_TYPES = ['snowflake', 'databricks']
export const WRITE_DB_TYPES = DB_TYPES.filter((t) => !READ_ONLY_DB_TYPES.includes(t))
export const DIALECTS = [
  { value: 'postgres', label: 'PostgreSQL' },
  { value: 'mysql', label: 'MySQL' },
  { value: 'sqlite', label: 'SQLite' },
  { value: 'sqlserver', label: 'SQL Server' },
  { value: 'clickhouse', label: 'ClickHouse' },
  { value: 'generic', label: 'Generic SQL' },
]
export const WRITE_MODES = [
  { value: 'append', label: 'Append rows' },
  { value: 'overwrite', label: 'Replace the table contents' },
  { value: 'upsert', label: 'Upsert on key columns' },
]

export function DatabaseTarget({
  ctx,
  uriPlaceholder = 'postgres://user:pass@host:5432/db',
  types = DB_TYPES,
}: {
  ctx: FormCtx
  uriPlaceholder?: string
  types?: string[]
}) {
  const conn = str(ctx.get('conn_id'))
  return (
    <>
      <ConnectionField
        ctx={ctx}
        uriKey="uri"
        types={types}
        noneLabel="Enter a connection URI instead"
      />
      {!conn && (
        <TextField
          ctx={ctx}
          name="uri"
          label="Connection URI"
          mono
          placeholder={uriPlaceholder}
          required
          hint="Stored in the pipeline as written. Prefer a saved connection for credentials."
        />
      )}
      <TestConnection connId={conn || undefined} uri={str(ctx.get('uri')) || undefined} />
    </>
  )
}
