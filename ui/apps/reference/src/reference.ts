import type { ComponentType } from 'react'

/** One component of `@brokoli/ui`, or a few that only make sense together. */
export type Entry = {
  /** The exports it shows. The test fails for a component that no entry shows. */
  of: string[]
  /** When to use it, and when something else is right. */
  use: string
  /** Each state it can be in, by its name. An example is a component, so it may keep state. */
  states: Record<string, ComponentType>
}

export type Section = { title: string; file: string; entries: Entry[] }
