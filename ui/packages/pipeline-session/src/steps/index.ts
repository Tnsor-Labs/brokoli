import { applyPipelines } from './apply-pipelines'
import { bash } from './bash'
import { code } from './code'
import { condition } from './condition'
import { contractGate } from './contract-gate'
import { datasetFilter } from './dataset-filter'
import { datasetMap } from './dataset-map'
import { dbt } from './dbt'
import { group } from './group'
import { join } from './join'
import { migrate } from './migrate'
import { notify } from './notify'
import { qualityCheck } from './quality-check'
import { sinkApi } from './sink-api'
import { sinkDb } from './sink-db'
import { sinkFile } from './sink-file'
import { sourceApi } from './source-api'
import { sourceDb } from './source-db'
import { sourceFile } from './source-file'
import { sqlGenerate } from './sql-generate'
import { task } from './task'
import { transform } from './transform'
import { union } from './union'
import { wait } from './wait'
import type { StepType } from './step'

/**
 * The types of steps the server knows (models/pipeline.go), in the order the
 * library shows them. A new type is a file next to this one and a line here.
 */
export const STEPS: StepType[] = [
  sourceFile,
  sourceApi,
  sourceDb,
  transform,
  code,
  join,
  qualityCheck,
  contractGate,
  sqlGenerate,
  sinkFile,
  sinkDb,
  sinkApi,
  dbt,
  notify,
  bash,
  migrate,
  condition,
  applyPipelines,
  wait,
  union,
  datasetMap,
  datasetFilter,
  task,
  group,
]
