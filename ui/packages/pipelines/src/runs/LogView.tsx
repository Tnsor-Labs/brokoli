import { memo, useEffect, useMemo, useRef, useState, type RefObject } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowDown, Copy, Download, WrapText } from 'lucide-react'
import { downloadText, runApi, runLogsKey, watchKey, type LogEntry, type Run } from '@brokoli/api'
import { Button, IconButton, LoadError, SearchInput, Select, cx, useToast } from '@brokoli/ui'
import { keys } from '../keys'
import { Waiting } from './Waiting'
import { blocks, filterLines, matches, rowsOf } from './logs'
import { isActive, mergeLiveTail, type LiveLine } from './model'

/** One line of the log on the screen, in pixels: the same as `--rn-line` in the styles. */
const LINE = 20
const timeFmt = new Intl.DateTimeFormat(undefined, { hour: '2-digit', minute: '2-digit', second: '2-digit', fractionalSecondDigits: 3, hourCycle: 'h23' })

function formatStamp(ts: string) {
  const d = new Date(ts)
  return Number.isNaN(d.getTime()) ? ts : timeFmt.format(d)
}

/*
 * The log of a run, or of one step: the full history over REST, plus the live tail over SODP while
 * the run is active. The view follows new lines only while the reader is at the bottom; scrolling
 * up pauses it instead of yanking the page back.
 */
export function LogView({ run, step, nodeNames, onWhole }: { run: Run; step: string | null; nodeNames: Record<string, string>; onWhole: () => void }) {
  const queryClient = useQueryClient()
  const toast = useToast()
  const history = useQuery({ queryKey: keys.runLogs(run.id), queryFn: () => runApi.logs(run.id) })
  const [lines, setLines] = useState<LogEntry[]>([])
  const [level, setLevel] = useState('all')
  const [search, setSearch] = useState('')
  const [wrap, setWrap] = useState(true)
  const [follow, setFollow] = useState(true)
  const [exporting, setExporting] = useState(false)
  const box = useRef<HTMLDivElement>(null)
  const inner = useRef<HTMLDivElement>(null)
  const active = isActive(run.status)

  useEffect(() => {
    if (history.data) setLines(history.data)
  }, [history.data])

  // Live tail while the run is active. A null value (the key was evicted) is ignored, never shown as "no logs".
  useEffect(() => {
    if (!active || !history.data) return
    return watchKey<LiveLine[]>(runLogsKey(run.id), (tail) => {
      if (tail) setLines((shown) => mergeLiveTail(shown, tail, run.id))
    })
  }, [active, history.data, run.id])

  // When the run finishes, reload the authoritative history (full fields, full precision).
  const wasActive = useRef(active)
  useEffect(() => {
    if (wasActive.current && !active) void queryClient.invalidateQueries({ queryKey: keys.runLogs(run.id) })
    wasActive.current = active
  }, [active, queryClient, run.id])

  const visible = useMemo(() => filterLines(lines, { step, level, search }), [lines, step, level, search])
  const shownBlocks = useMemo(() => blocks(visible), [visible])

  // To the end when lines come, and when a block that was only guessed gets its real height.
  const toEnd = () => box.current && (box.current.scrollTop = box.current.scrollHeight)
  const following = useRef(follow)
  following.current = follow
  useEffect(() => setFollow(true), [step])
  useEffect(() => {
    if (follow) toEnd()
  }, [visible, follow, wrap])
  const drawn = shownBlocks.length > 0
  useEffect(() => {
    if (!inner.current || typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver(() => following.current && toEnd())
    observer.observe(inner.current)
    return () => observer.disconnect()
  }, [drawn])

  const onScroll = () => {
    const el = box.current
    if (!el) return
    const atEnd = el.scrollHeight - el.scrollTop - el.clientHeight < 24
    if (atEnd !== follow) setFollow(atEnd)
  }

  const download = async () => {
    setExporting(true)
    try {
      const file = await runApi.exportLogs(run.id)
      downloadText(file.filename, file.text)
    } catch (e) {
      toast.error('Could not download the logs', e)
    } finally {
      setExporting(false)
    }
  }
  const copy = () =>
    navigator.clipboard.writeText(visible.map((l) => `${l.timestamp} ${l.level} ${nodeNames[l.node_id] ?? l.node_id} ${l.message}`).join('\n')).then(
      () => toast.success('Copied', `${visible.length} ${visible.length === 1 ? 'line' : 'lines'}`),
      (e) => toast.error('Could not copy', e),
    )

  if (history.isError) return <LoadError what="The log" error={history.error} onRetry={history.refetch} />
  return (
    <div className="rn-logs">
      <div className="rn-logs-bar">
        <SearchInput value={search} onChange={setSearch} placeholder="Find in the log" />
        <Select value={level} onChange={(e) => setLevel(e.target.value)} aria-label="Least level">
          <option value="all">All levels</option>
          <option value="info">Info and above</option>
          <option value="warning">Warnings and errors</option>
          <option value="error">Errors only</option>
        </Select>
        <span className="rn-logs-count" role="status">
          {history.isPending ? '' : `${visible.length.toLocaleString()} ${visible.length === 1 ? 'line' : 'lines'}`}
          {active && ', live'}
        </span>
        <IconButton size="sm" label={wrap ? 'Do not wrap long lines' : 'Wrap long lines'} active={wrap} onClick={() => setWrap((v) => !v)}>
          <WrapText size={15} aria-hidden="true" />
        </IconButton>
        <IconButton size="sm" label="Copy these lines" onClick={() => void copy()} disabled={!visible.length}>
          <Copy size={14} aria-hidden="true" />
        </IconButton>
        <IconButton size="sm" label="Download the whole log" onClick={() => void download()} disabled={exporting || !lines.length}>
          <Download size={15} aria-hidden="true" />
        </IconButton>
      </div>
      <div ref={box} className={cx('rn-log', wrap && 'is-wrapped', step && 'is-of-step')} onScroll={onScroll} role="log" aria-live={active ? 'polite' : 'off'} aria-busy={history.isPending} tabIndex={0}>
        {history.isPending ? (
          <Waiting rows={9} label="Loading the log" />
        ) : !visible.length ? (
          <div className="rn-log-empty">
            {search || level !== 'all' ? 'No line matches.' : active ? 'Waiting for the first line.' : step ? 'This step wrote nothing.' : 'This run wrote nothing.'}
            {step && !search && level === 'all' && lines.length > 0 && (
              <button type="button" className="bk-link" onClick={onWhole}>
                Show the whole run
              </button>
            )}
          </div>
        ) : (
          <div ref={inner}>
            {shownBlocks.map((block, i) => (
              <Block key={i} block={block} root={box} search={search} wrap={wrap} nodeNames={step ? undefined : nodeNames} />
            ))}
          </div>
        )}
      </div>
      {!follow && visible.length > 0 && (
        <Button size="sm" className="rn-log-end" icon={<ArrowDown size={14} aria-hidden="true" />} onClick={() => setFollow(true)}>
          {active ? 'Follow' : 'To the end'}
        </Button>
      )}
    </div>
  )
}

/** Draws its lines only near the part in sight; elsewhere it keeps their place. */
const Block = memo(
  function Block({
    block,
    root,
    search,
    wrap,
    nodeNames,
  }: {
    block: LogEntry[]
    root: RefObject<HTMLDivElement | null>
    search: string
    wrap: boolean
    nodeNames?: Record<string, string>
  }) {
    const place = useRef<HTMLDivElement>(null)
    const height = useRef(0)
    const [near, setNear] = useState(typeof IntersectionObserver === 'undefined')
    useEffect(() => {
      if (!place.current || typeof IntersectionObserver === 'undefined') return
      const observer = new IntersectionObserver(
        ([e]) => {
          if (!e.isIntersecting && place.current) height.current = place.current.offsetHeight
          setNear(e.isIntersecting)
        },
        { root: root.current, rootMargin: '800px 0px' },
      )
      observer.observe(place.current)
      return () => observer.disconnect()
    }, [root])
    // A height that was measured with other lines or another width says nothing.
    useEffect(() => {
      height.current = 0
    }, [block.length, wrap, nodeNames])
    return (
      <div ref={place} style={near ? undefined : { height: height.current || rowsOf(block) * LINE }}>
        {near &&
          block.map((l, i) => (
            <div key={i} className={cx('rn-line', `is-${l.level === 'warn' ? 'warning' : l.level}`)}>
              <time>{formatStamp(l.timestamp)}</time>
              <b>{l.level === 'warning' ? 'warn' : l.level}</b>
              {nodeNames && <span className="rn-line-step">{nodeNames[l.node_id] ?? l.node_id}</span>}
              <span className="rn-line-text">{matches(l.message, search).map((t, j) => (j % 2 ? <mark key={j}>{t}</mark> : t))}</span>
            </div>
          ))}
      </div>
    )
  },
  // A block is cut anew with every line that comes: it is the same while its first, its last and its size are.
  (a, b) =>
    a.search === b.search && a.wrap === b.wrap && a.nodeNames === b.nodeNames && a.block.length === b.block.length && a.block[0] === b.block[0] && a.block.at(-1) === b.block.at(-1),
)
