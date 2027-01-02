import { useSearchParams } from 'react-router-dom'

export const VIEWS = ['logs', 'data', 'queries', 'provenance', 'history'] as const
export type View = (typeof VIEWS)[number]
/** In the address when somebody chose the whole run, which a failed run does not open with. */
const WHOLE = 'all'

type Place = { run?: string; step?: string | null; view?: View }

/*
 * Which run, step and view the page shows. They are in the address, so a link leads to the log of
 * one step, and Back returns to what was there before.
 */
export function useRunAddress() {
  const [params, setParams] = useSearchParams()
  const step = params.get('step')
  const view = params.get('view') as View
  return {
    run: params.get('run'),
    /** Undefined when nobody chose; null for the whole run. */
    step: step === null ? undefined : step === WHOLE ? null : step,
    view: VIEWS.includes(view) ? view : ('logs' as View),
    go: (to: Place) =>
      setParams((p) => {
        if (to.run !== undefined && to.run !== p.get('run')) {
          p.set('run', to.run)
          // Another run has its own place to look at first.
          p.delete('step')
        }
        if (to.step !== undefined) p.set('step', to.step ?? WHOLE)
        if (to.view) p.set('view', to.view)
        return p
      }),
  }
}
