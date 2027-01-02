/** The S3 settings that have fields of their own. The server keeps them in the extra settings, which it never shows again. */
export type S3Fields = { endpoint: string; pathStyle: boolean }

/**
 * What a save sends as the extra settings of an S3 connection: what was typed
 * as JSON, with the fields on top. undefined leaves the stored ones alone.
 * That matters, because what is sent replaces all of them, keys included.
 */
export function s3Extra(typed: string, fields: S3Fields): string | undefined {
  const extra = typed.trim() ? (JSON.parse(typed) as Record<string, unknown>) : {}
  if (fields.endpoint.trim()) extra.endpoint = fields.endpoint.trim()
  if (fields.pathStyle) extra.use_path_style = true
  return Object.keys(extra).length ? JSON.stringify(extra) : undefined
}

/** Why a change of the fields alone cannot be saved over stored settings. */
export function s3Problem(typed: string, fields: S3Fields, stored: boolean): string | undefined {
  const changed = Boolean(fields.endpoint.trim()) || fields.pathStyle
  return stored && changed && !typed.trim()
    ? 'The stored settings are replaced as a whole. Enter all of them above too, with the bucket and its keys.'
    : undefined
}
