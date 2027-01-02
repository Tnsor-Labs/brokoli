import { useMemo, useState, type ReactNode } from 'react'
import { useInfiniteQuery, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, useNavigate } from 'react-router-dom'
import { CalendarClock, History, LayoutGrid, ListTree, PencilLine, Play, SlidersHorizontal } from 'lucide-react'
import { pipelineApi, schedulerApi, shortId } from '@brokoli/api'
import { useSession } from '@brokoli/auth'
import { Badge, Button, EmptyState, LoadError, Menu, Skeleton, useToast } from '@brokoli/ui'
import { FAILURE, SUCCESS, keys, paths } from '../keys'
import { useNow, useRunActivity } from '../live'
import { BackfillDialog, RunParamsDialog, backfillMessage } from './Dialogs'
import { ChangeRequests } from './ChangeRequests'
import { Generated } from './Generated'
import { PlanDialog } from './PlanDialog'
import { RunDetail, RunLoading } from './RunDetail'
import { RunStrip } from './RunStrip'
import { useRunAddress } from './address'
import { isActive, usualDuration } from './model'
import './runs.css'

const PAGE = 50

/** When a pipeline runs, in words: the server reads its schedule and says what it means. */
function Schedule({ cron, zone }: { cron: string; zone?: string }) {
  const said = useQuery({ queryKey: keys.schedule(cron, zone ?? ''), queryFn: () => schedulerApi.preview(cron, zone ?? ''), enabled: Boolean(cron), staleTime: Infinity })
  return (
    <span className="rn-schedule" title={cron}>
      <CalendarClock size={14} aria-hidden="true" />
      {!cron ? 'Runs when started' : said.data?.valid ? said.data.description : cron}
    </span>
  )
}

export function RunsPage({ pipelineId, extra }: { pipelineId: string; extra?: ReactNode }) {
  const session = useSession()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const toast = useToast()
  const address = useRunAddress()
  const [dialog, setDialog] = useState<'params' | 'backfill' | 'plan' | null>(null)
  const [starting, setStarting] = useState(false)
  const pipeline = useQuery({ queryKey: keys.pipeline(pipelineId), queryFn: () => pipelineApi.get(pipelineId) })
  const runs = useInfiniteQuery({
    queryKey: keys.runs(pipelineId),
    queryFn: ({ pageParam }) => pipelineApi.runsPage(pipelineId, pageParam, PAGE),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => (last.has_next && last.cursor ? last.cursor : undefined),
  })
  const list = useMemo(() => runs.data?.pages.flatMap((p) => p.items ?? []) ?? [], [runs.data])
  // The newest when the page opens. A run that starts later does not take the page from the reader.
  const [newest, setNewest] = useState<string | null>(null)
  if (!newest && list.length) setNewest(list[0].id)
  const selectedId = address.run ?? newest
  const now = useNow(list.some((r) => isActive(r.status)) ? 1000 : 30_000)

  useRunActivity(() => {
    void queryClient.invalidateQueries({ queryKey: keys.runs(pipelineId) })
    if (selectedId) {
      void queryClient.invalidateQueries({ queryKey: keys.run(selectedId), exact: true })
      void queryClient.invalidateQueries({ queryKey: keys.runEvents(selectedId) })
      void queryClient.invalidateQueries({ queryKey: keys.runInstances(selectedId) })
      void queryClient.invalidateQueries({ queryKey: keys.runProvenance(selectedId) })
    }
  })

  const p = pipeline.data
  const canRun = session.can('pipelines.run')
  const runBlocked = !p ? 'Loading' : p.draft ? 'A draft cannot run. Publish it from the editor first.' : ''

  const start = async (runParams?: Record<string, string>) => {
    const result = await pipelineApi.run(pipelineId, runParams)
    toast.success('Run started', `It is run ${shortId(result.id)}.`)
    await queryClient.invalidateQueries({ queryKey: keys.runs(pipelineId) })
    address.go({ run: result.id })
  }
  const runNow = async () => {
    setStarting(true)
    try {
      await start()
    } catch (e) {
      toast.error('The run did not start', e)
    } finally {
      setStarting(false)
    }
  }

  if (pipeline.isError)
    return (
      <div className="rn-page">
        <LoadError what="This pipeline" error={pipeline.error} onRetry={pipeline.refetch} />
        <Link to={paths.list}>Back to pipelines</Link>
      </div>
    )

  const ended = list.filter((r) => SUCCESS.has(r.status) || FAILURE.has(r.status))
  const well = ended.filter((r) => SUCCESS.has(r.status)).length
  const at = list.findIndex((r) => r.id === selectedId)
  const before = at < 0 ? undefined : list.slice(at + 1).find((r) => SUCCESS.has(r.status))
  return (
    <div className="rn-page">
      <header className="rn-top">
        <div>
          <nav className="bk-crumbs" aria-label="Breadcrumb">
            <Link to={paths.list}>Pipelines</Link>
            <span aria-hidden="true">/</span>
          </nav>
          <h1>{p?.name ?? <Skeleton width={220} height={22} />}</h1>
          {p?.draft && <Badge tone="warning">Draft</Badge>}
          {p?.enabled === false && <Badge tone="queued">Paused</Badge>}
          {p && <Schedule cron={p.schedule} zone={p.schedule_timezone} />}
        </div>
        <div className="rn-actions">
          <Menu
            label="More for this pipeline"
            items={[
              { id: 'grid', label: 'All runs, step by step', icon: <LayoutGrid size={15} />, onSelect: () => navigate(paths.grid(pipelineId)) },
              { id: 'plan', label: 'Execution plan', icon: <ListTree size={15} />, onSelect: () => setDialog('plan') },
              ...(canRun
                ? ([
                    'separator',
                    { id: 'params', label: 'Run with parameters', icon: <SlidersHorizontal size={15} />, onSelect: () => setDialog('params'), disabled: Boolean(runBlocked) },
                    {
                      id: 'backfill',
                      label: 'Run for past dates',
                      icon: <History size={15} />,
                      onSelect: () => setDialog('backfill'),
                      disabled: Boolean(runBlocked) || !p?.schedule,
                      hint: p && !p.schedule ? 'needs a schedule' : undefined,
                    },
                  ] as const)
                : []),
            ]}
          />
          <Button size="sm" icon={<PencilLine size={14} aria-hidden="true" />} onClick={() => navigate(paths.editor(pipelineId))}>
            Open editor
          </Button>
          {canRun && (
            <Button size="sm" variant="primary" icon={<Play size={14} aria-hidden="true" />} disabled={Boolean(runBlocked)} title={runBlocked || 'Run now'} loading={starting} onClick={runNow}>
              Run now
            </Button>
          )}
        </div>
      </header>

      <ChangeRequests pipelineId={pipelineId} fromGit={p?.source === 'git'} />
      {p && <Generated pipeline={p} />}
      {extra}

      {runs.isError ? (
        <LoadError what="The runs" error={runs.error} onRetry={runs.refetch} />
      ) : runs.isPending || !p ? (
        <>
          <Skeleton height={44} />
          <RunLoading />
        </>
      ) : !list.length && !address.run ? (
        <EmptyState
          icon={<Play size={20} aria-hidden="true" />}
          title="It has not run yet"
          action={
            canRun && !runBlocked ? (
              <Button variant="primary" onClick={runNow} loading={starting}>
                Run now
              </Button>
            ) : p.draft ? (
              <Button onClick={() => navigate(paths.editor(pipelineId))}>Open editor</Button>
            ) : undefined
          }
        >
          {runBlocked || 'After the first run, its steps, its log and its data are here.'}
        </EmptyState>
      ) : (
        <>
          <div className="rn-runs">
            <RunStrip
              runs={list}
              selected={selectedId}
              now={now}
              onSelect={(id) => address.go({ run: id })}
              older={runs.hasNextPage ? { load: () => void runs.fetchNextPage(), loading: runs.isFetchingNextPage } : undefined}
            />
            {ended.length > 0 && (
              <p>
                <strong>
                  {well} of {ended.length}
                </strong>{' '}
                succeeded
              </p>
            )}
          </div>
          {selectedId && (
            <RunDetail
              key={selectedId}
              pipeline={p}
              runId={selectedId}
              now={now}
              usual={usualDuration(list)}
              before={before}
              step={address.step}
              view={address.view}
              onStep={(step) => address.go({ run: selectedId, step })}
              onView={(view) => address.go({ run: selectedId, view })}
              onSelectRun={(id) => address.go({ run: id })}
            />
          )}
        </>
      )}

      {dialog === 'plan' && <PlanDialog pipelineId={pipelineId} names={Object.fromEntries((p?.nodes ?? []).map((n) => [n.id, n.name || n.id]))} onClose={() => setDialog(null)} />}
      {dialog === 'params' && p && <RunParamsDialog defaults={p.params} onRun={start} onClose={() => setDialog(null)} />}
      {dialog === 'backfill' && p && (
        <BackfillDialog
          pipelineId={pipelineId}
          schedule={p.schedule}
          timezone={p.schedule_timezone}
          onClose={() => setDialog(null)}
          onDone={(plan) => {
            toast.success('Backfill accepted', backfillMessage(plan))
            void queryClient.invalidateQueries({ queryKey: keys.runs(pipelineId) })
          }}
        />
      )}
    </div>
  )
}
