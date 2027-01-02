import { useConnections } from '../forms/fields'

/* What the steps that read and write files share. */

/**
 * Connection types a file node reads and writes through: the transports
 * engine/file_transport.go opens. What `path` means differs per transport,
 * so each carries its own wording.
 */
export const FILE_LOCATIONS: Record<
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
export const FILE_TYPES = Object.keys(FILE_LOCATIONS)

/** The saved connection's type, once the connection list has loaded. */
export function useConnectionType(connId: string): string | undefined {
  const connections = useConnections()
  return connId ? connections.data?.find((c) => c.conn_id === connId)?.type : undefined
}

export function inferFileFormat(path: string) {
  const p = path.toLowerCase()
  if (p.endsWith('.csv') || p.endsWith('.tsv')) return 'csv'
  if (p.endsWith('.sql')) return 'sql'
  return 'json'
}
