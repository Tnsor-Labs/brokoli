// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { PortsModal } from './PortsModal'

afterEach(cleanup)

const show = (choices: { from_port?: string; to_port?: string }[]) => {
  const onConnect = vi.fn()
  render(
    <PortsModal
      from="Split"
      to="Report"
      choices={choices}
      onClose={() => {}}
      onConnect={onConnect}
    />,
  )
  return onConnect
}

describe('choosing the ports of a connection', () => {
  it('connects the output to the input that was chosen', async () => {
    const onConnect = show([
      { from_port: 'orders', to_port: 'paid' },
      { from_port: 'orders', to_port: 'returned' },
      { from_port: 'refunds', to_port: 'paid' },
      { from_port: 'refunds', to_port: 'returned' },
    ])
    await userEvent.selectOptions(screen.getByLabelText('Output of Split'), 'refunds')
    await userEvent.selectOptions(screen.getByLabelText('Input of Report'), 'returned')
    await userEvent.click(screen.getByRole('button', { name: 'Connect' }))
    expect(onConnect).toHaveBeenCalledWith({ from_port: 'refunds', to_port: 'returned' })
  })

  it('asks only for the side that has a choice', async () => {
    const onConnect = show([{ from_port: 'orders' }, { from_port: 'refunds' }])
    expect(screen.queryByLabelText('Input of Report')).toBeNull()
    await userEvent.click(screen.getByRole('button', { name: 'Connect' }))
    expect(onConnect).toHaveBeenCalledWith({ from_port: 'orders' })
  })
})
