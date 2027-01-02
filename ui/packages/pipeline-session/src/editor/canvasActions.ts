import { createContext, useContext } from 'react'
import type { Place } from '../operations'

/** What a card or a connection on the canvas can ask the editor to do. */
export interface CanvasActions {
  /** Offers the steps that fit at a place, in a list next to what was pressed. */
  add: (place: Place, next: DOMRect) => void
  removeEdge: (index: number) => void
  /** Why a connection is not possible, or null. */
  problem: (from: string, to: string) => string | null
}

/** Null on a graph that is only looked at. */
export const CanvasActionsContext = createContext<CanvasActions | null>(null)
export const useCanvasActions = () => useContext(CanvasActionsContext)
