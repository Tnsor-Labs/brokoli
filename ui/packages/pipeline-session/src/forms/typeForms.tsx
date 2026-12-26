import type { ComponentType } from 'react'
import { Callout, Field, Input } from '@brokoli/ui'
import {
  isConditionSupported,
  joinOutputSchema,
  outputSchemaForNode,
  type DatasetSchema,
} from '../document'
import {
  CheckField,
  ConnectionField,
  DatasetSchemaField,
  LegacyKeyNotice,
  ListField,
  MapField,
  NumberField,
  ScriptField,
  Section,
  SelectField,
  TestConnection,
  TextField,
  str,
  type FormCtx,
  type TypeFormProps,
  useConnections,
} from './fields'
import { QualityRules } from './QualityRules'
import { TransformRules } from './TransformRules'
import { ContractGate } from './ContractGate'

/** Connection types the engine can build a database URI for (models/connection.go BuildsURI). */
const DB_TYPES = [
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
/** The subset sink_db and migrate can write to: Snowflake, Oracle and Databricks are read-only (the engine refuses their writes by name). */
const READ_ONLY_DB_TYPES = ['snowflake', 'oracle', 'databricks']
const WRITE_DB_TYPES = DB_TYPES.filter((t) => !READ_ONLY_DB_TYPES.includes(t))
const HTTP_TYPES = ['http']
const DBT_TYPES = ['postgres', 'mysql', 'clickhouse']
/**
 * Connection types a file node reads and writes through: the transports
 * engine/file_transport.go opens. What `path` means differs per transport,
 * so each carries its own wording.
 */
const FILE_LOCATIONS: Record<
  string,
  { where: string; read: string; write: string; delivery?: string }
> = {
  sftp: {
    where: "A path on the SFTP server. A relative path starts in the connection's base directory.",
    read: 'inbound/orders.csv',
    write: 'outbound/orders.csv',
    delivery:
      'The file is written under a temporary name and renamed into place once complete, so a reader never sees it half-written.',
  },
  s3: {
    where: "An object key in the connection's bucket, used literally: a prefix is part of the key.",
    read: 'incoming/orders.csv',
    write: 'processed/orders.csv',
  },
  gcs: {
    where:
      "An object name in the connection's bucket, used literally: a prefix is part of the name.",
    read: 'incoming/orders.csv',
    write: 'processed/orders.csv',
    delivery:
      'The object is created only when its upload completes; a failed write leaves an existing object unchanged.',
  },
  azure_blob: {
    where:
      "A blob name in the connection's container, used literally: a virtual directory is part of the name.",
    read: 'incoming/orders.csv',
    write: 'processed/orders.csv',
    delivery:
      'The blob is committed only once completely written; a failed write leaves an existing blob unchanged.',
  },
}
const FILE_TYPES = Object.keys(FILE_LOCATIONS)

/** The saved connection's type, once the connection list has loaded. */
function useConnectionType(connId: string): string | undefined {
  const connections = useConnections()
  return connId ? connections.data?.find((c) => c.conn_id === connId)?.type : undefined
}
const DIALECTS = [
  { value: 'postgres', label: 'PostgreSQL' },
  { value: 'mysql', label: 'MySQL' },
  { value: 'sqlite', label: 'SQLite' },
  { value: 'sqlserver', label: 'SQL Server' },
  { value: 'clickhouse', label: 'ClickHouse' },
  { value: 'generic', label: 'Generic SQL' },
]
const WRITE_MODES = [
  { value: 'append', label: 'Append rows' },
  { value: 'overwrite', label: 'Replace the table contents' },
  { value: 'upsert', label: 'Upsert on key columns' },
]

function DatabaseTarget({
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

function SourceFile({ ctx }: TypeFormProps) {
  const connId = str(ctx.get('conn_id'))
  const picks = str(ctx.get('pick')) === 'newest'
  const moveTo = str((ctx.get('after_read') as { move_to?: unknown } | undefined)?.move_to)
  const remote = !!connId
  const location = FILE_LOCATIONS[useConnectionType(connId) ?? '']
  return (
    <Section title="File">
      <ConnectionField
        ctx={ctx}
        types={FILE_TYPES}
        label="Location"
        noneLabel="This server's data directories"
        hint="With a connection the file is fetched from that SFTP server, S3 bucket, Cloud Storage bucket or Azure Blob container."
      />
      <TextField
        ctx={ctx}
        name="path"
        label="File path"
        mono
        required
        templatable
        placeholder={
          picks
            ? remote
              ? 'incoming/orders_*.csv'
              : '/data/orders_*.csv'
            : remote
              ? (location?.read ?? 'incoming/orders.csv')
              : '/data/input.csv'
        }
        hint={
          remote
            ? [location?.where, 'The format comes from the extension: .csv, .json, .xml or .xlsx.']
                .filter(Boolean)
                .join(' ')
            : "The format comes from the extension: .csv, .json, .xml or .xlsx. The path must be inside the server's data directories."
        }
      />
      <SelectField
        ctx={ctx}
        name="pick"
        label="Which file"
        defaultLabel="the one the path names"
        options={[{ value: 'newest', label: 'The newest that matches' }]}
        hint={
          picks
            ? 'The file name in the path is a pattern: * is any characters, ? is one. The run reads the most recently modified match, and fails if there is none.'
            : undefined
        }
      />
      <Field
        label="Move to after the run"
        hint={
          moveTo
            ? 'Moved once every step has succeeded. A run that fails leaves the file where it is.'
            : 'A directory, or empty to leave the file in place.'
        }
      >
        <Input
          mono
          value={moveTo}
          placeholder={remote ? 'archive/' : '/data/archive/'}
          onChange={(e) =>
            ctx.set(
              { after_read: e.target.value ? { move_to: e.target.value } : undefined },
              `field:${ctx.node.id}:after_read`,
            )
          }
        />
      </Field>
      <LegacyKeyNotice ctx={ctx} name="format">
        The engine picks the reader from the file extension and ignores this setting.
      </LegacyKeyNotice>
      <DatasetSchemaField ctx={ctx} />
    </Section>
  )
}

function SourceApi({ ctx }: TypeFormProps) {
  const method = str(ctx.get('method')) || 'GET'
  const response = str(ctx.get('response')) || 'dataset'
  const legacy = str(ctx.get('response_path'))
  return (
    <>
      <Section title="Request">
        <ConnectionField
          ctx={ctx}
          types={HTTP_TYPES}
          noneLabel="No connection (full URL below)"
          hint="A connection supplies the base URL, headers and credentials."
        />
        <TextField
          ctx={ctx}
          name="url"
          label="URL"
          mono
          required
          templatable
          placeholder={ctx.get('conn_id') ? '/v1/orders' : 'https://api.example.com/v1/orders'}
          hint={
            ctx.get('conn_id')
              ? "A path starting with / is appended to the connection's base URL."
              : undefined
          }
        />
        <SelectField
          ctx={ctx}
          name="method"
          label="Method"
          options={['GET', 'POST', 'PUT', 'PATCH', 'DELETE']}
          defaultLabel="GET"
        />
        {['POST', 'PUT', 'PATCH'].includes(method) && (
          <TextField
            ctx={ctx}
            name="body"
            label="Request body"
            multiline
            mono
            rows={5}
            templatable
            placeholder='{"since": "${interval.start}"}'
            hint="Sent as written. Set a Content-Type header if the API needs one."
          />
        )}
        <MapField ctx={ctx} name="params" label="Query parameters" addLabel="Add a parameter" />
        <MapField
          ctx={ctx}
          name="headers"
          label="Headers"
          addLabel="Add a header"
          keyPlaceholder="Header-Name"
        />
      </Section>
      {response === 'dataset' && (
        <Section title="Dataset schema">
          <DatasetSchemaField ctx={ctx} />
        </Section>
      )}
      <Section title="Response">
        <SelectField
          ctx={ctx}
          name="response"
          label="Treat the response as"
          defaultLabel="a dataset of records"
          options={[
            { value: 'dataset', label: 'A dataset of records' },
            { value: 'scalar', label: 'A single value' },
            { value: 'artifact', label: 'A file artifact' },
          ]}
        />
        {response === 'dataset' && (
          <TextField
            ctx={ctx}
            name="records"
            label="Records path"
            mono
            placeholder="data.items"
            hint="Dot path to the array of records. Leave empty when the body is the array."
          />
        )}
        {response === 'scalar' && (
          <TextField ctx={ctx} name="value_path" label="Value path" mono placeholder="meta.total" />
        )}
        <LegacyKeyNotice
          ctx={ctx}
          name="response_path"
          fix={{
            label: 'Move it to Records path',
            patch: { records: legacy, response_path: undefined },
          }}
        >
          The engine reads the record location from "Records path". The old setting "{legacy}" is
          ignored.
        </LegacyKeyNotice>
      </Section>
    </>
  )
}

function SourceDb({ ctx }: TypeFormProps) {
  return (
    <Section title="Query">
      <DatabaseTarget ctx={ctx} />
      <ScriptField ctx={ctx} name="query" label="SQL query" language="sql" required />
      <DatasetSchemaField ctx={ctx} />
    </Section>
  )
}

function Transform({ ctx, nodes, edges }: TypeFormProps) {
  const input = edges.find((edge) => edge.to === ctx.node.id)
  const inputSchema = input ? outputSchemaForNode(input.from, nodes, edges) : undefined
  return (
    <Section title="Rules" description="Applied in order to every row.">
      <TransformRules ctx={ctx} inputSchema={inputSchema} />
    </Section>
  )
}

function Code({ ctx }: TypeFormProps) {
  const language = str(ctx.get('language')) || 'python'
  const bundle = ctx.get('task_bundle') as { digest?: string } | undefined
  return (
    <>
      <Section title="Script">
        <SelectField
          ctx={ctx}
          name="language"
          label="Language"
          defaultLabel="Python"
          options={[
            { value: 'python', label: 'Python' },
            { value: 'typescript', label: 'TypeScript' },
          ]}
        />
        {bundle ? (
          <Callout tone="info" title="Runs a task bundle">
            This node runs the packaged bundle{' '}
            {bundle.digest ? <code>{bundle.digest.slice(0, 19)}</code> : ''} published by an SDK. A
            script cannot be added alongside it.
          </Callout>
        ) : (
          <ScriptField
            ctx={ctx}
            name="script"
            label="Script"
            language={language === 'typescript' ? 'typescript' : 'python'}
            required
          />
        )}
        {language === 'typescript' ? (
          <TextField
            ctx={ctx}
            name="node_path"
            label="Node.js executable"
            mono
            placeholder="Detected automatically (Node 20 or newer)"
          />
        ) : (
          <TextField
            ctx={ctx}
            name="python_path"
            label="Python executable"
            mono
            placeholder="python3, or /path/to/venv/bin/python"
          />
        )}
      </Section>
      <Section title="Limits">
        <NumberField ctx={ctx} name="timeout" label="Timeout (seconds)" defaultValue={30} min={1} />
        <NumberField
          ctx={ctx}
          name="max_memory_mb"
          label="Memory limit (MB)"
          defaultValue="server limit"
          min={1}
        />
        <NumberField
          ctx={ctx}
          name="max_cpu_seconds"
          label="CPU limit (seconds)"
          defaultValue="server limit"
          min={1}
        />
      </Section>
    </>
  )
}

function Join({ ctx, nodes, edges }: TypeFormProps) {
  const inputEdges = edges.filter((e) => e.to === ctx.node.id)
  const inputs = inputEdges.map((e) => nodes.find((n) => n.id === e.from)?.name ?? e.from)
  const leftSchema = inputEdges[0]
    ? outputSchemaForNode(inputEdges[0].from, nodes, edges)
    : undefined
  const rightSchema = inputEdges[1]
    ? outputSchemaForNode(inputEdges[1].from, nodes, edges)
    : undefined
  const preview = joinOutputSchema(leftSchema, rightSchema, ctx.node.config ?? {})
  const leftKey = str(ctx.get('left_key'))
  const rightKey = str(ctx.get('right_key')) || leftKey
  const keyError = (schema: DatasetSchema | undefined, key: string, side: string) =>
    schema && key && !schema.columns.some((column) => column.name === key)
      ? `${side} key is not in the declared columns.`
      : undefined
  return (
    <>
      <Section
        title="Join"
        description={
          inputs.length === 2
            ? `Left: ${inputs[0]}. Right: ${inputs[1]}. The first connection made is the left side.`
            : 'Connect exactly two inputs. The first connection made is the left side.'
        }
      >
        <SelectField
          ctx={ctx}
          name="join_type"
          label="Join type"
          defaultLabel="inner"
          options={[
            { value: 'inner', label: 'Inner (matching rows only)' },
            { value: 'left', label: 'Left (all left rows)' },
            { value: 'right', label: 'Right (all right rows)' },
            { value: 'full', label: 'Full (all rows)' },
          ]}
        />
        <SchemaKeyField
          ctx={ctx}
          name="left_key"
          label="Left key column"
          schema={leftSchema}
          error={keyError(leftSchema, leftKey, 'Left')}
          placeholder="customer_id"
          required
        />
        <SchemaKeyField
          ctx={ctx}
          name="right_key"
          label="Right key column"
          schema={rightSchema}
          error={keyError(rightSchema, rightKey, 'Right')}
          placeholder="Same as the left key"
          hint="Right-side columns with a clashing name get a right_ prefix."
        />
        <SelectField
          ctx={ctx}
          name="collision_policy"
          label="Name collisions"
          defaultLabel="prefix right-side columns"
          options={[
            { value: 'error', label: 'Reject collisions' },
            { value: 'prefix', label: 'Prefix with right_' },
            { value: 'alias', label: 'Prefix with an alias' },
          ]}
        />
        {str(ctx.get('collision_policy')) === 'alias' && (
          <TextField
            ctx={ctx}
            name="right_alias"
            label="Right-side alias"
            mono
            required
            placeholder="right_customer"
          />
        )}
      </Section>
      <Section
        title="Output schema"
        description="Derived from declared upstream schemas. Runtime-inferred columns appear after the join runs."
      >
        {preview.error ? (
          <Callout tone="danger" title="Output schema cannot be derived">
            {preview.error}
          </Callout>
        ) : preview.columns ? (
          <SchemaColumns columns={preview.columns} />
        ) : (
          <p className="ps-form-note">
            Declare schemas on both inputs to preview the join output here.
          </p>
        )}
      </Section>
    </>
  )
}

function SchemaKeyField({
  ctx,
  name,
  label,
  schema,
  error,
  placeholder,
  hint,
  required,
}: {
  ctx: FormCtx
  name: string
  label: string
  schema?: DatasetSchema
  error?: string
  placeholder?: string
  hint?: string
  required?: boolean
}) {
  const value = str(ctx.get(name))
  const list = `${ctx.node.id}-${name}-columns`
  return (
    <>
      <Field
        label={label}
        hint={hint}
        error={error || (required && !value.trim() ? 'Required' : undefined)}
        required={required}
      >
        <Input
          value={value}
          mono
          placeholder={placeholder}
          list={schema ? list : undefined}
          onChange={(event) =>
            ctx.set({ [name]: event.target.value }, `field:${ctx.node.id}:${name}`)
          }
        />
      </Field>
      {schema && (
        <datalist id={list}>
          {schema.columns.map((column) => (
            <option key={column.name} value={column.name} />
          ))}
        </datalist>
      )}
    </>
  )
}

function SchemaColumns({ columns }: { columns: { name: string; type?: { kind?: string } }[] }) {
  return (
    <dl className="ps-schema-columns">
      {columns.map((column) => (
        <div key={column.name}>
          <dt>
            <code>{column.name}</code>
          </dt>
          <dd>{column.type?.kind ?? 'unknown'}</dd>
        </div>
      ))}
    </dl>
  )
}

function QualityCheck({ ctx, nodes, edges }: TypeFormProps) {
  const input = edges.find((edge) => edge.to === ctx.node.id)
  const inputSchema = input ? outputSchemaForNode(input.from, nodes, edges) : undefined
  return (
    <Section title="Checks">
      <SelectField
        ctx={ctx}
        name="on_failure"
        label="Default when a check fails"
        defaultLabel="warn and continue"
        options={[
          { value: 'block', label: 'Block the run' },
          { value: 'warn', label: 'Warn and continue' },
        ]}
      />
      <QualityRules ctx={ctx} schema={inputSchema} />
    </Section>
  )
}

function SqlGenerate({ ctx }: TypeFormProps) {
  return (
    <Section
      title="SQL output"
      description="Produces one row with a sql_output column; connect it to a File Output (SQL) or a Database Sink."
    >
      <TextField ctx={ctx} name="table" label="Table name" mono required />
      <SelectField
        ctx={ctx}
        name="dialect"
        label="Dialect"
        options={DIALECTS}
        defaultLabel="Generic SQL"
      />
      <NumberField ctx={ctx} name="batch_size" label="Rows per INSERT" defaultValue={100} min={1} />
      <CheckField ctx={ctx} name="create_table" label="Include CREATE TABLE IF NOT EXISTS" />
    </Section>
  )
}

function inferFileFormat(path: string) {
  const p = path.toLowerCase()
  if (p.endsWith('.csv') || p.endsWith('.tsv')) return 'csv'
  if (p.endsWith('.sql')) return 'sql'
  return 'json'
}

function SinkFile({ ctx }: TypeFormProps) {
  const path = str(ctx.get('path'))
  const gzip = str(ctx.get('compress')) === 'gzip'
  const inferred = inferFileFormat(gzip ? path.replace(/\.gz$/, '') : path)
  const effective = str(ctx.get('format')) || inferred
  const connId = str(ctx.get('conn_id'))
  const remote = !!connId
  const connType = useConnectionType(connId)
  const location = FILE_LOCATIONS[connType ?? '']
  return (
    <Section title="File">
      <ConnectionField
        ctx={ctx}
        types={FILE_TYPES}
        label="Location"
        noneLabel="This server's data directories"
        hint="With a connection the file is delivered to that SFTP server, S3 bucket, Cloud Storage bucket or Azure Blob container."
      />
      <TextField
        ctx={ctx}
        name="path"
        label="Output path"
        mono
        required
        templatable
        placeholder={remote ? (location?.write ?? 'processed/orders.csv') : '/output/result.csv'}
        hint={
          remote
            ? [location?.where, location?.delivery].filter(Boolean).join(' ') || undefined
            : undefined
        }
      />
      <SelectField
        ctx={ctx}
        name="format"
        label="Format"
        options={['csv', 'json', 'sql']}
        defaultLabel={`from the extension (${inferred})`}
      />
      <SelectField
        ctx={ctx}
        name="compress"
        label="Compression"
        options={['gzip']}
        defaultLabel="none"
        hint={
          gzip && !path.endsWith('.gz')
            ? 'The path is used as written: end it with .gz, so that readers unpack it.'
            : undefined
        }
      />
      {(connType === 's3' || connType === 'azure_blob') && (
        <NumberField
          ctx={ctx}
          name="part_size_mb"
          label="Part size (MiB)"
          defaultValue={16}
          min={5}
          max={1024}
          hint={`A file can have ${connType === 's3' ? '10,000' : '50,000'} parts. Set a larger size for a file over ${connType === 's3' ? '156' : '781'} GiB; an upload holds up to four parts in memory.`}
        />
      )}
      {path.toLowerCase().endsWith('.tsv') && (
        <p className="ps-form-warning">.tsv files are written comma-separated.</p>
      )}
      {effective === 'sql' && (
        <>
          <TextField
            ctx={ctx}
            name="table"
            label="Table name"
            mono
            placeholder="Taken from the file name"
          />
          <SelectField
            ctx={ctx}
            name="dialect"
            label="Dialect"
            options={DIALECTS}
            defaultLabel="Generic SQL"
          />
          <NumberField
            ctx={ctx}
            name="batch_size"
            label="Rows per INSERT"
            defaultValue={100}
            min={1}
          />
          <CheckField ctx={ctx} name="create_table" label="Include CREATE TABLE IF NOT EXISTS" />
        </>
      )}
    </Section>
  )
}

function SinkDb({ ctx, nodes, edges }: TypeFormProps) {
  const fromSqlGenerate = edges.some(
    (e) => e.to === ctx.node.id && nodes.find((n) => n.id === e.from)?.type === 'sql_generate',
  )
  const input = edges.find((edge) => edge.to === ctx.node.id)
  const inputSchema = input ? outputSchemaForNode(input.from, nodes, edges) : undefined
  const mode = str(ctx.get('mode')) || 'append'
  return (
    <>
      <Section title="Destination">
        <DatabaseTarget ctx={ctx} types={WRITE_DB_TYPES} />
        <TextField
          ctx={ctx}
          name="table"
          label="Table"
          mono
          required={!fromSqlGenerate}
          templatable
          placeholder="analytics.orders"
          hint={
            fromSqlGenerate
              ? 'Optional: the upstream SQL Generate node supplies the statements.'
              : 'schema.table is allowed.'
          }
        />
      </Section>
      <Section title="Write behaviour">
        <SelectField
          ctx={ctx}
          name="mode"
          label="Mode"
          options={WRITE_MODES}
          defaultLabel="append rows"
        />
        {mode === 'upsert' && (
          <ListField
            ctx={ctx}
            name="key_columns"
            label="Key columns"
            required
            placeholder="id"
            schema={inputSchema}
            hint="Rows with the same key are updated instead of inserted. ClickHouse does not support upsert."
          />
        )}
        {mode === 'overwrite' && (
          <CheckField
            ctx={ctx}
            name="truncate"
            label="Use TRUNCATE"
            description="Faster than DELETE on large tables."
          />
        )}
        <CheckField ctx={ctx} name="create_table" label="Create the table if it does not exist" />
        <TextField
          ctx={ctx}
          name="table_engine"
          label="Table engine (ClickHouse)"
          mono
          placeholder="MergeTree ORDER BY id"
        />
      </Section>
    </>
  )
}

function SinkApi({ ctx }: TypeFormProps) {
  return (
    <Section
      title="Request"
      description="Rows are sent as JSON arrays, one request per batch. Any HTTP status of 400 or above fails the node."
    >
      <ConnectionField ctx={ctx} types={HTTP_TYPES} noneLabel="No connection (full URL below)" />
      <TextField
        ctx={ctx}
        name="url"
        label="URL"
        mono
        required
        templatable
        placeholder="https://api.example.com/ingest"
      />
      <SelectField
        ctx={ctx}
        name="method"
        label="Method"
        options={['POST', 'PUT', 'PATCH']}
        defaultLabel="POST"
      />
      <NumberField
        ctx={ctx}
        name="batch_size"
        label="Rows per request"
        defaultValue={100}
        min={1}
      />
      <MapField
        ctx={ctx}
        name="headers"
        label="Headers"
        addLabel="Add a header"
        keyPlaceholder="Header-Name"
        hint="Content-Type: application/json is always sent."
      />
    </Section>
  )
}

function Migrate({ ctx }: TypeFormProps) {
  const mode = str(ctx.get('mode')) || 'append'
  return (
    <>
      <Section title="Source">
        <ConnectionField
          ctx={ctx}
          idKey="source_conn_id"
          uriKey="source_uri"
          types={DB_TYPES}
          label="Source connection"
          noneLabel="Enter a source URI instead"
        />
        {!ctx.get('source_conn_id') && (
          <TextField ctx={ctx} name="source_uri" label="Source URI" mono required />
        )}
        <ScriptField ctx={ctx} name="source_query" label="Source query" language="sql" required />
      </Section>
      <Section title="Destination">
        <ConnectionField
          ctx={ctx}
          idKey="dest_conn_id"
          uriKey="dest_uri"
          types={WRITE_DB_TYPES}
          label="Destination connection"
          noneLabel="Enter a destination URI instead"
        />
        {!ctx.get('dest_conn_id') && (
          <TextField ctx={ctx} name="dest_uri" label="Destination URI" mono required />
        )}
        <TextField
          ctx={ctx}
          name="dest_table"
          label="Destination table"
          mono
          required
          templatable
        />
        <SelectField
          ctx={ctx}
          name="dialect"
          label="Dialect"
          options={DIALECTS}
          defaultLabel="inferred from the destination"
        />
        <SelectField
          ctx={ctx}
          name="mode"
          label="Mode"
          options={WRITE_MODES}
          defaultLabel="append rows"
        />
        {mode === 'upsert' && (
          <ListField ctx={ctx} name="key_columns" label="Key columns" required />
        )}
        <NumberField
          ctx={ctx}
          name="chunk_size"
          label="Rows per chunk"
          defaultValue={5000}
          min={1}
        />
        <CheckField ctx={ctx} name="create_table" label="Create the table if it does not exist" />
      </Section>
    </>
  )
}

const CONDITION_EXAMPLES = [
  'row_count > 0',
  'column_exists("email")',
  'null_pct("email") < 5',
  'max("amount") <= 10000',
  'always_true',
]

function Condition({ ctx }: TypeFormProps) {
  const expr = str(ctx.get('expression'))
  const supported = !expr || isConditionSupported(expr)
  return (
    <Section
      title="Condition"
      description="Connections leaving this node are marked true or false. Downstream nodes on the branch that does not match are skipped."
    >
      <Field
        label="Expression"
        error={
          supported
            ? undefined
            : 'Not in the supported grammar. Under IR 2.1 the server rejects it; under IR 2.0 it silently evaluates to false.'
        }
        hint={
          !expr
            ? 'Empty passes everything through as true.'
            : supported
              ? 'Supported expression.'
              : undefined
        }
      >
        <Input
          mono
          value={expr}
          placeholder="row_count > 0"
          onChange={(e) =>
            ctx.set({ expression: e.target.value }, `field:${ctx.node.id}:expression`)
          }
        />
      </Field>
      <div className="ps-examples">
        {CONDITION_EXAMPLES.map((ex) => (
          <button
            key={ex}
            type="button"
            onClick={() => ctx.set({ expression: ex })}
            disabled={ctx.readonly}
          >
            {ex}
          </button>
        ))}
      </div>
    </Section>
  )
}

function Dbt({ ctx }: TypeFormProps) {
  const conn = str(ctx.get('conn_id'))
  return (
    <>
      <Section title="Command">
        <SelectField
          ctx={ctx}
          name="command"
          label="Command"
          options={['run', 'test', 'build', 'seed', 'snapshot', 'compile', 'ls']}
          defaultLabel="run"
        />
        <TextField
          ctx={ctx}
          name="select"
          label="Select models"
          mono
          placeholder="All models"
          hint="dbt selection syntax, passed as --select."
        />
        <TextField ctx={ctx} name="project_dir" label="Project directory" mono placeholder="." />
      </Section>
      <Section title="Warehouse">
        <ConnectionField
          ctx={ctx}
          types={DBT_TYPES}
          noneLabel="Use the project's own profiles.yml"
          hint="With a connection, Brokoli writes the dbt profile for you."
        />
        {conn ? (
          <>
            <TextField ctx={ctx} name="target_schema" label="Schema to build into" mono required />
            <TextField
              ctx={ctx}
              name="output_model"
              label="Output model"
              mono
              placeholder="Optional"
              hint="Hands this model's table to downstream nodes."
            />
          </>
        ) : (
          <TextField
            ctx={ctx}
            name="target"
            label="Profile target"
            mono
            placeholder="The profile's default"
          />
        )}
        {conn && ctx.get('profiles_dir') !== undefined && (
          <p className="ps-form-warning">
            A profiles directory is set; it takes precedence over the connection.
          </p>
        )}
      </Section>
      <Section title="Advanced">
        <TextField ctx={ctx} name="profiles_dir" label="Profiles directory" mono />
        <TextField
          ctx={ctx}
          name="profile"
          label="Profile name"
          mono
          placeholder="From dbt_project.yml"
        />
        <NumberField ctx={ctx} name="threads" label="Threads" defaultValue={4} min={1} />
        <TextField
          ctx={ctx}
          name="vars"
          label="Variables"
          multiline
          mono
          rows={3}
          placeholder="{key: value}"
          hint="YAML or JSON, passed as --vars."
        />
      </Section>
    </>
  )
}

function Notify({ ctx }: TypeFormProps) {
  const slack = str(ctx.get('notify_type')) === 'slack'
  return (
    <Section title="Notification">
      <SelectField
        ctx={ctx}
        name="notify_type"
        label="Send via"
        defaultLabel="webhook"
        options={[
          { value: 'webhook', label: 'Webhook' },
          { value: 'slack', label: 'Slack' },
        ]}
      />
      <TextField
        ctx={ctx}
        name="webhook_url"
        label={slack ? 'Slack webhook URL' : 'Webhook URL'}
        mono
        required
      />
      {slack && (
        <TextField ctx={ctx} name="channel" label="Channel" mono placeholder="#data-alerts" />
      )}
      <TextField
        ctx={ctx}
        name="message"
        label="Message"
        multiline
        rows={3}
        placeholder="Pipeline {{pipeline}} completed"
        hint="{{pipeline}}, {{run_id}} and {{rows}} are filled in."
      />
    </Section>
  )
}

function Bash({ ctx }: TypeFormProps) {
  return (
    <>
      <Section
        title="Command"
        description="Runs on the worker as a trusted shell command. Do not use this node for untrusted pipeline authors."
      >
        <ScriptField ctx={ctx} name="command" label="Bash command" language="bash" required />
        <TextField
          ctx={ctx}
          name="working_dir"
          label="Working directory"
          mono
          placeholder="A private temporary directory"
          hint="Must be inside the worker's allowed data directories. Without it, the command gets a private directory that is removed afterwards."
        />
      </Section>
      <Section
        title="Environment"
        description="Added to the filtered worker environment. Values may use ${param.*} and ${var.*}; this is how they reach the command."
      >
        <MapField ctx={ctx} name="env" label="Environment variables" addLabel="Add variable" />
      </Section>
    </>
  )
}

function Wait({ ctx }: TypeFormProps) {
  const condition = str(ctx.get('condition'))
  return (
    <Section
      title="Wait for"
      description="The run is parked, without holding a run slot, until the condition is met or the timeout passes."
    >
      <SelectField
        ctx={ctx}
        name="condition"
        label="Condition"
        required
        options={[
          { value: 'file_exists', label: 'A file exists' },
          { value: 'http', label: 'A URL answers' },
          { value: 'interval_elapsed', label: 'The interval has ended' },
          { value: 'pipeline', label: 'Another pipeline succeeded' },
        ]}
      />
      {condition === 'file_exists' && (
        <TextField ctx={ctx} name="path" label="Path" mono required />
      )}
      {condition === 'http' && (
        <>
          <TextField ctx={ctx} name="url" label="URL" mono required />
          <NumberField ctx={ctx} name="expect_status" label="Expected status" defaultValue={200} />
        </>
      )}
      {condition === 'interval_elapsed' && (
        <TextField ctx={ctx} name="offset" label="Extra delay" mono placeholder="15m" />
      )}
      {condition === 'pipeline' && (
        <TextField ctx={ctx} name="pipeline_id" label="Pipeline" mono required hint="Its pipeline_id, or its internal id." />
      )}
      <TextField
        ctx={ctx}
        name="poll_interval"
        label="Check every"
        mono
        placeholder="30s"
        hint="A duration such as 30s, 5m or 1h."
      />
      <TextField
        ctx={ctx}
        name="timeout"
        label="Give up after"
        mono
        placeholder="6h"
        hint="A duration. This is the wait timeout, not a run attempt timeout."
      />
    </Section>
  )
}

function Union({ ctx }: TypeFormProps) {
  return (
    <Section title="Union">
      <p className="ps-form-note">
        Concatenates every connected input into one dataset. Connect at least two inputs, or one
        from a fan-out node.
      </p>
      {str(ctx.get('mode')) && str(ctx.get('mode')) !== 'union' && (
        <p className="ps-form-warning">Unsupported mode "{str(ctx.get('mode'))}".</p>
      )}
    </Section>
  )
}

function ApplyPipelines({ ctx }: TypeFormProps) {
  return (
    <Section
      title="Generated pipelines"
      description="One input row per pipeline: a key that names it from run to run, and its definition in pipeline. It acts with the permissions of whoever last saved this pipeline."
    >
      <SelectField
        ctx={ctx}
        name="apply"
        label="Changes"
        defaultLabel="review each change"
        options={[
          { value: 'review', label: 'Review each change' },
          { value: 'auto', label: 'Apply automatically' },
        ]}
        hint="With review, new pipelines start paused and changes wait as change requests."
      />
      <NumberField
        ctx={ctx}
        name="max_pipelines"
        label="Most pipelines"
        defaultValue={100}
        min={1}
      />
      <NumberField
        ctx={ctx}
        name="max_nodes"
        label="Most nodes per pipeline"
        defaultValue={500}
        min={1}
      />
      <CheckField
        ctx={ctx}
        name="allow_empty"
        label="Allow an empty result"
        description="An empty result retires every pipeline this one made. Without this, the run fails instead."
      />
      <CheckField
        ctx={ctx}
        name="run_on_input_change"
        label="Run when the input changes"
        description="Runs after another pipeline in this workspace writes a file or table that this one reads. Its schedule still applies."
      />
    </Section>
  )
}

function Task({ ctx }: TypeFormProps) {
  const bundle = ctx.get('task_bundle') as { digest?: string; format?: string } | undefined
  return (
    <>
      <Section
        title="Task bundle"
        description="Task nodes are authored and published with the Python or TypeScript SDK."
      >
        {bundle?.digest ? (
          <dl className="ps-facts">
            <dt>Digest</dt>
            <dd className="bk-mono">{bundle.digest}</dd>
            <dt>Format</dt>
            <dd className="bk-mono">{bundle.format ?? 'unknown'}</dd>
          </dl>
        ) : (
          <Callout tone="danger">This task node has no bundle and cannot run.</Callout>
        )}
        {ctx.node.interface && (
          <pre className="ps-json-preview">{JSON.stringify(ctx.node.interface, null, 2)}</pre>
        )}
      </Section>
      <Section title="Limits">
        <NumberField ctx={ctx} name="timeout" label="Timeout (seconds)" defaultValue={30} min={1} />
        <NumberField
          ctx={ctx}
          name="max_memory_mb"
          label="Memory limit (MB)"
          defaultValue="server limit"
          min={1}
        />
        <NumberField
          ctx={ctx}
          name="max_cpu_seconds"
          label="CPU limit (seconds)"
          defaultValue="server limit"
          min={1}
        />
      </Section>
    </>
  )
}

function DatasetFunction({ ctx }: TypeFormProps) {
  const fn = (ctx.get('function') as { name?: string; script?: string } | undefined) ?? {}
  const setFn = (patch: Record<string, unknown>, key?: string) =>
    ctx.set(
      {
        function: Object.fromEntries(
          Object.entries({ ...fn, ...patch }).filter(([, v]) => v !== undefined && v !== ''),
        ),
      },
      key,
    )
  return (
    <Section title="Function">
      <Field label="Function name" required error={!fn.name ? 'Required' : undefined}>
        <Input
          mono
          value={fn.name ?? ''}
          onChange={(e) => setFn({ name: e.target.value }, `field:${ctx.node.id}:fn`)}
        />
      </Field>
      <ScriptField
        ctx={{
          ...ctx,
          get: (k) => (k === '__fn_script' ? fn.script : ctx.get(k)),
          set: (patch) => setFn({ script: patch.__fn_script }),
        }}
        name="__fn_script"
        label="Function script"
        language="python"
        required
      />
      <NumberField ctx={ctx} name="timeout" label="Timeout (seconds)" defaultValue={30} min={1} />
    </Section>
  )
}

export const TYPE_FORMS: Record<string, ComponentType<TypeFormProps>> = {
  source_file: SourceFile,
  source_api: SourceApi,
  source_db: SourceDb,
  transform: Transform,
  code: Code,
  join: Join,
  quality_check: QualityCheck,
  contract_gate: ContractGate,
  sql_generate: SqlGenerate,
  sink_file: SinkFile,
  sink_db: SinkDb,
  sink_api: SinkApi,
  migrate: Migrate,
  condition: Condition,
  dbt: Dbt,
  notify: Notify,
  bash: Bash,
  wait: Wait,
  union: Union,
  task: Task,
  dataset_map: DatasetFunction,
  dataset_filter: DatasetFunction,
  apply_pipelines: ApplyPipelines,
}

/** Types whose own form owns `timeout` (a script timeout or a duration), so the shared execution section must not show one. */
export const OWNS_TIMEOUT = new Set(['code', 'task', 'wait', 'dataset_map', 'dataset_filter'])
