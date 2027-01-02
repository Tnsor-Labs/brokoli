import { Filter } from 'lucide-react'
import { DatasetFunction } from './dataset-function'
import type { StepType } from './step'

// Authored through the SDKs: it is shown and edited, and not offered for adding.
export const datasetFilter: StepType = {
  type: 'dataset_filter',
  label: 'Dataset Filter',
  glyph: Filter,
  description: 'Keep the partitions a function selects',
  family: 'processing',
  input: true,
  output: true,
  maxInputs: 1,
  Form: DatasetFunction,
  ownsTimeout: true,
}
