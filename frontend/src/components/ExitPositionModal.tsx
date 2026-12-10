import { createSignal, createEffect, Show } from 'solid-js'
import type { PositionItem } from '../api'
import { ExitSquareIcon, SyncIcon, InfoIcon } from './icons'
import { useEscapeKey } from '../utils/useEscapeKey'

export interface ExitPositionModalProps {
  open: boolean
  position: PositionItem | null
  accountLabel: string
  isMaster?: boolean
  onConfirm: (pos: PositionItem) => Promise<void> | void
  onCancel: () => void
}

export function ExitPositionModal(props: ExitPositionModalProps) {
  const [submitting, setSubmitting] = createSignal(false)
  const [error, setError] = createSignal<string | null>(null)

  createEffect(() => {
    if (props.open) {
      setSubmitting(false)
      setError(null)
    }
  })

  useEscapeKey({
    enabled: () => Boolean(props.open && props.position),
    canDismiss: () => !submitting(),
    onEscape: () => props.onCancel(),
  })

  const exitSide = () => {
    if (!props.position) return 'SELL'
    return props.position.qty < 0 ? 'BUY' : 'SELL'
  }

  const exitQty = () => {
    if (!props.position) return 0
    return Math.abs(props.position.qty)
  }

  const handleConfirm = async () => {
    const pos = props.position
    if (!pos) return
    setSubmitting(true)
    setError(null)
    try {
      await props.onConfirm(pos)
    } catch (err: unknown) {
      setError(err instanceof Error ? err.message : 'Position exit failed')
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <Show when={props.open && props.position}>
      {(pos) => (
        <div
          role="dialog"
          aria-label="Confirm Exit Position"
          class="confirm-modal-overlay"
          onClick={(e) => {
            if (e.target === e.currentTarget && !submitting()) props.onCancel()
          }}
        >
          <div class="confirm-modal square-off-modal" onClick={(e) => e.stopPropagation()}>
            <div class="square-off-modal-header">
              <div class="header-title-row">
                <h3>Exit Position</h3>
                <ExitSquareIcon class="square-off-header-icon" />
              </div>
              <div class="target-name-row">
                <span class="target-name">
                  {props.isMaster ? `Master: ${props.accountLabel}` : `Follower: ${props.accountLabel}`}
                </span>
                <span
                  class={`info-tooltip-trigger ${props.isMaster ? 'tooltip-danger' : 'tooltip-warning'}`}
                  data-tooltip={
                    props.isMaster
                      ? 'Exiting this Master position will exit the proportional quantity (scaled by each follower clone factor, capped at their open position) on all enabled followers.'
                      : 'Only this follower position will be exited. Master and peer followers remain untouched.'
                  }
                  aria-label="Info"
                >
                  <InfoIcon size={14} />
                </span>
              </div>
            </div>

            <Show when={error()}>
              <div role="alert" class="square-off-error-banner">
                {error()}
              </div>
            </Show>

            <div class="square-off-positions-section">
              <div class="square-off-table-wrapper">
                <table class="square-off-table">
                  <thead>
                    <tr>
                      <th>Symbol</th>
                      <th>Product</th>
                      <th class="text-right">Open Qty</th>
                      <th class="text-right">Exit Order</th>
                    </tr>
                  </thead>
                  <tbody>
                    <tr>
                      <td class="font-semibold">{pos().instrument}</td>
                      <td>
                        <span class="product-badge">{pos().product}</span>
                      </td>
                      <td class={`text-right ${pos().qty > 0 ? 'text-success' : 'text-danger'}`}>
                        {pos().qty > 0 ? `+${pos().qty}` : pos().qty}
                      </td>
                      <td class="text-right font-mono">
                        {exitSide()} {exitQty()} @ MARKET
                      </td>
                    </tr>
                  </tbody>
                </table>
              </div>
            </div>

            <p class="text-muted" style={{ 'font-size': '12px', 'line-height': '1.45', 'white-space': 'normal' }}>
              {props.isMaster
                ? 'Exiting this Master position will also exit the proportional quantity (scaled by clone factor, capped at open position) on all enabled followers. Pending open orders for this contract will be cancelled first.'
                : 'Only this follower account will place a MARKET counter-order after cancelling pending open orders for this contract.'}
            </p>

            <div class="confirm-modal-actions">
              <button
                type="button"
                class="confirm-modal-cancel"
                onClick={props.onCancel}
                disabled={submitting()}
              >
                Cancel
              </button>
              <button
                type="button"
                class="confirm-modal-confirm square-off-confirm-btn"
                onClick={handleConfirm}
                disabled={submitting()}
              >
                <Show when={submitting()} fallback={<ExitSquareIcon />}>
                  <SyncIcon spinning={true} />
                </Show>
                <span>{submitting() ? 'Exiting...' : 'Confirm Exit'}</span>
              </button>
            </div>
          </div>
        </div>
      )}
    </Show>
  )
}
