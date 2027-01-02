import type { Pipeline } from './types'

/** What to say next to "Duplicated": the server turns off a copy that would run together with the original. */
export const copiedNote = (copy: Pick<Pipeline, 'enabled'>) =>
  copy.enabled
    ? undefined
    : 'It is off, so that it does not run together with the original. Turn it on when it is ready.'
