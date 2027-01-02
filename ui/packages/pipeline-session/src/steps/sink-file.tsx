import { FileDown } from 'lucide-react'
import { CheckField, ConnectionField, NumberField, Section, SelectField, TextField, str, type TypeFormProps } from '../forms/fields'
import { DIALECTS } from './database'
import { FILE_LOCATIONS, FILE_TYPES, inferFileFormat, useConnectionType } from './files'
import type { StepType } from './step'
import { dots, file, trimmed } from './words'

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

export const sinkFile: StepType = {
  type: 'sink_file',
  label: 'File Output',
  glyph: FileDown,
  description: 'Write rows to a CSV, JSON or SQL file',
  family: 'output',
  input: true,
  output: false,
  maxInputs: 1,
  group: 'Outputs',
  says: (c) => dots(file(c.path), trimmed(c.conn_id)),
  Form: SinkFile,
}
