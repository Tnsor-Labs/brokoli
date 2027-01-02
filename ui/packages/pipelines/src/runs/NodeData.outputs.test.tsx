// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { runApi, type NodePreview, type NodeRun } from '@brokoli/api'
import { NodeData } from './NodeData'

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

function show(preview: NodePreview) {
  vi.spyOn(runApi, 'preview').mockResolvedValue(preview)
  vi.spyOn(runApi, 'profile').mockRejectedValue(new Error('no profile'))
  render(
    <QueryClientProvider client={new QueryClient()}>
      <NodeData runId="r" node={{ node_id: 'split', row_count: 71 } as NodeRun} name="Split" />
    </QueryClientProvider>,
  )
}

describe('the output sample of a run', () => {
  it('shows each output of a node that names them', async () => {
    const orders = { output: 'orders', columns: ['id'], rows: [{ id: 'order 1' }], total_rows: 1 }
    const refunds = {
      output: 'refunds',
      columns: ['id'],
      rows: [{ id: 'refund 1' }],
      total_rows: 70,
      truncated: true,
    }
    show({ ...orders, more: [refunds] })
    expect(await screen.findByText('order 1')).toBeTruthy()
    expect(screen.getByText('All 1 rows.')).toBeTruthy()
    await userEvent.click(screen.getByRole('radio', { name: /refunds/ }))
    expect(screen.getByText('refund 1')).toBeTruthy()
    expect(screen.getByText('A sample: 1 of 70 rows.')).toBeTruthy()
  })

  it('has nothing to choose for any other node', async () => {
    show({ columns: ['id'], rows: [{ id: 'order 1' }], truncated: true })
    expect(await screen.findByText('A sample: 1 of 71 rows.')).toBeTruthy()
    expect(screen.queryByRole('radiogroup', { name: 'Output' })).toBeNull()
  })
})
