import { Waypoints } from 'lucide-react'
import { DatasetFunction } from './dataset-function'
import type { StepType } from './step'

// Authored through the SDKs: it is shown and edited, and not offered for adding.
export const datasetMap: StepType = {
  type: 'dataset_map',
  label: 'Dataset Map',
  glyph: Waypoints,
  description: 'Apply a function to every partition',
  family: 'processing',
  input: true,
  output: true,
  maxInputs: 1,
  Form: DatasetFunction,
  ownsTimeout: true,
}
