import { ShieldCheck } from 'lucide-react'
import { ContractGate } from '../forms/ContractGate'
import type { StepType } from './step'

export const contractGate: StepType = {
  type: 'contract_gate',
  label: 'Contract Gate',
  glyph: ShieldCheck,
  description: 'Validate rows against a versioned data contract',
  family: 'processing',
  input: true,
  output: true,
  maxInputs: 1,
  group: 'Processing',
  Form: ContractGate,
}
