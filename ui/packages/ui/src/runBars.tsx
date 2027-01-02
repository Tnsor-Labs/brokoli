import { statusMeta } from './feedback'

/** The latest runs as bars in the colour of how each ended, the newest first; a slot without a run is an outline. */
export function RunBars({ statuses, slots = 5 }: { statuses: string[] | null | undefined; slots?: number }) {
  const known = (statuses ?? []).filter(Boolean).slice(0, slots)
  const label = known.length
    ? `Last ${known.length} run${known.length === 1 ? '' : 's'}, newest first: ${known.map((s) => statusMeta(s).label).join(', ')}`
    : 'No runs yet'
  return (
    <span className="bk-run-bars" role="img" aria-label={label} title={label}>
      {Array.from({ length: slots }, (_, i) => (
        <i key={i} className={known[i] ? `bk-tone-${statusMeta(known[i]).tone}` : 'is-empty'} />
      ))}
    </span>
  )
}
