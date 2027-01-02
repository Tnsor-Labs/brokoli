import type { Section } from '../reference'
import { actions } from './actions'
import { data } from './data'
import { feedback } from './feedback'
import { forms } from './forms'
import { foundations } from './foundations'
import { identity } from './identity'
import { layout } from './layout'
import { overlays } from './overlays'

export const SECTIONS: Section[] = [
  foundations,
  actions,
  forms,
  feedback,
  data,
  overlays,
  layout,
  identity,
]
