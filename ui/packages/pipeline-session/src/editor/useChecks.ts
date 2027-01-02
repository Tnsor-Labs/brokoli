import { useCallback, useEffect, useMemo, useState } from 'react'
import { pipelineApi, type NodeIssue } from '@brokoli/api'
import { disabledNodeMessage } from '../capabilities'
import { nodeWarnings } from '../document'
import type { Doc } from './useDocument'

/** `todo` is a step that nobody has set up yet: it lacks settings, and that is no mistake. */
export type Issue = { level: 'error' | 'warning' | 'todo'; errors: string[]; warnings: string[] }

/** How far the server's check of the steps as they are now has come. */
export type CheckState = 'checking' | 'done' | 'failed'

/** The server's "'path' is required for sink_file", for a person who sees a form with a field Path. */
export const inWords = (message: string) =>
  message.replace(/^'(\w+(?:' or '\w+)*)' is required for \w+$/, (_, keys: string) => {
    // A saved connection or its address: one choice in the form.
    const text = keys.includes('conn_id')
      ? 'connection'
      : keys.replaceAll("' or '", ' or ').replaceAll('_', ' ')
    return `${text[0].toUpperCase()}${text.slice(1)} is missing`
  })

/** How long after the last change the server is asked. */
const PAUSE = 600

/**
 * What is wrong with each step, found while the pipeline is edited: what the
 * editor sees by itself at once, and what the server says shortly after.
 */
export function useChecks(
  doc: Doc | null,
  disabledTypes: ReadonlySet<string>,
): { issues: Map<string, Issue>; state: CheckState; again: () => void } {
  const [server, setServer] = useState<Map<string, NodeIssue>>(new Map())
  const [state, setState] = useState<CheckState>('checking')
  const [asked, setAsked] = useState(0)
  const nodes = doc?.nodes
  const ask = useCallback(
    async (signal: AbortSignal) => {
      if (!doc) return
      try {
        const list = await pipelineApi.checkNodes(
          { ...doc.pipeline, nodes: doc.nodes, edges: doc.edges },
          signal,
        )
        if (signal.aborted) return
        setServer(new Map(list.map((i) => [i.node_id, i])))
        setState('done')
      } catch {
        // No answer is not the answer that all is well.
        if (!signal.aborted) setState('failed')
      }
    },
    // Only the steps are checked: a move of the schedule or a connection asks nothing.
    [nodes], // eslint-disable-line react-hooks/exhaustive-deps
  )
  useEffect(() => {
    const controller = new AbortController()
    setState('checking')
    const timer = setTimeout(() => void ask(controller.signal), PAUSE)
    return () => {
      clearTimeout(timer)
      controller.abort()
    }
  }, [ask, asked])

  const again = useCallback(() => setAsked((n) => n + 1), [])

  const issues = useMemo(() => {
    const found = new Map<string, Issue>()
    for (const node of doc?.nodes ?? []) {
      const said = server.get(node.id)
      const refused = disabledTypes.has(node.type) ? [disabledNodeMessage(node.type)] : []
      const errors = [...new Set([...refused, ...(said?.errors ?? []).map(inWords)])]
      const warnings = [
        ...new Set([...(said?.warnings ?? []).map(inWords), ...nodeWarnings(node, doc!.edges)]),
      ]
      const untouched = !refused.length && !Object.keys(node.config ?? {}).length
      if (errors.length)
        found.set(node.id, { level: untouched ? 'todo' : 'error', errors, warnings })
      else if (warnings.length) found.set(node.id, { level: 'warning', errors, warnings })
    }
    return found
  }, [doc, server, disabledTypes])
  return { issues, state, again }
}
