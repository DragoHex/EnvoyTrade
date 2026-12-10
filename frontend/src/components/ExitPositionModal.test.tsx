import { render, screen } from '@solidjs/testing-library'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { ExitPositionModal } from './ExitPositionModal'
import type { PositionItem } from '../api'

describe('ExitPositionModal', () => {
  const longPos: PositionItem = {
    product: 'MIS',
    instrument: 'RELIANCE',
    qty: 10,
    avgPrice: '2500.00',
    ltp: '2510.00',
    mtm: '100.00',
  }

  const shortPos: PositionItem = {
    product: 'NRML',
    instrument: 'NIFTY26OCTFUT',
    qty: -75,
    avgPrice: '25000.00',
    ltp: '24950.00',
    mtm: '3750.00',
  }

  it('does not render when closed', () => {
    render(() => (
      <ExitPositionModal
        open={false}
        position={longPos}
        accountLabel="Follower A"
        onConfirm={() => {}}
        onCancel={() => {}}
      />
    ))
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('renders long position details with SELL exit side and follower isolation text', () => {
    render(() => (
      <ExitPositionModal
        open={true}
        position={longPos}
        accountLabel="Follower A"
        isMaster={false}
        onConfirm={() => {}}
        onCancel={() => {}}
      />
    ))

    expect(screen.getByRole('dialog', { name: 'Confirm Exit Position' })).toBeInTheDocument()
    expect(screen.getByText('Follower: Follower A')).toBeInTheDocument()
    expect(screen.getByText('RELIANCE')).toBeInTheDocument()
    expect(screen.getByText('MIS')).toBeInTheDocument()
    expect(screen.getByText('+10')).toBeInTheDocument()
    expect(screen.getByText('SELL 10 @ MARKET')).toBeInTheDocument()
    expect(screen.getByText(/Only this follower account will place a MARKET counter-order/i)).toBeInTheDocument()
  })

  it('renders short position details with BUY exit side and master cascade warning', () => {
    render(() => (
      <ExitPositionModal
        open={true}
        position={shortPos}
        accountLabel="Master 1"
        isMaster={true}
        onConfirm={() => {}}
        onCancel={() => {}}
      />
    ))

    expect(screen.getByText('Master: Master 1')).toBeInTheDocument()
    expect(screen.getByText('-75')).toBeInTheDocument()
    expect(screen.getByText('BUY 75 @ MARKET')).toBeInTheDocument()
    expect(screen.getByText(/exit the proportional quantity \(scaled by clone factor/i)).toBeInTheDocument()
  })

  it('shows inline error banner on failure and allows cancel', async () => {
    const onConfirm = vi.fn().mockRejectedValue(new Error('domain: broker is not reachable'))
    const onCancel = vi.fn()

    render(() => (
      <ExitPositionModal
        open={true}
        position={longPos}
        accountLabel="Follower A"
        onConfirm={onConfirm}
        onCancel={onCancel}
      />
    ))

    await userEvent.click(screen.getByRole('button', { name: 'Confirm Exit' }))
    expect(onConfirm).toHaveBeenCalledWith(longPos)
    expect(await screen.findByRole('alert')).toHaveTextContent('domain: broker is not reachable')
    expect(onCancel).not.toHaveBeenCalled()

    await userEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(onCancel).toHaveBeenCalled()
  })
})
