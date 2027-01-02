import { FileInput } from 'lucide-react'
import { Field, Input } from '@brokoli/ui'
import { ConnectionField, DatasetSchemaField, LegacyKeyNotice, Section, SelectField, TextField, str, type TypeFormProps } from '../forms/fields'
import { FILE_LOCATIONS, FILE_TYPES, useConnectionType } from './files'
import type { StepType } from './step'
import { dots, file, trimmed } from './words'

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

export const sourceFile: StepType = {
  type: 'source_file',
  label: 'File Source',
  glyph: FileInput,
  description: 'Read a CSV, JSON, XML or Excel file',
  family: 'source',
  input: false,
  output: true,
  maxInputs: 0,
  group: 'Sources',
  says: (c) => dots(file(c.path), trimmed(c.conn_id)),
  Form: SourceFile,
}
