import { createSignal, Show } from 'solid-js'
import { useAuth } from '../context/AuthContext'
import { ConsentNotice, CURRENT_CONSENT_VERSION } from './ConsentNotice'
import { SyncIcon } from './icons'

export function ConsentGateModal() {
  const { acceptConsent, logout } = useAuth()
  const [acceptedTerms, setAcceptedTerms] = createSignal(false)
  const [error, setError] = createSignal<string | null>(null)
  const [submitting, setSubmitting] = createSignal(false)

  const handleSubmit = async (e: Event) => {
    e.preventDefault()
    setError(null)
    if (!acceptedTerms()) {
      setError('You must accept the Terms of Service and Risk Disclosure to continue.')
      return
    }
    setSubmitting(true)
    try {
      await acceptConsent({
        acceptedTerms: true,
        consentVersion: CURRENT_CONSENT_VERSION,
      })
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to record consent')
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <div
      role="dialog"
      aria-modal="true"
      aria-label="Terms & Risk Disclosure"
      style={{
        position: 'fixed',
        inset: 0,
        background: 'rgba(0, 0, 0, 0.65)',
        display: 'flex',
        'align-items': 'center',
        'justify-content': 'center',
        padding: '1rem',
        'z-index': 1000,
      }}
    >
      <div
        style={{
          width: '100%',
          'max-width': '480px',
          background: 'var(--color-surface)',
          border: '1px solid var(--color-border)',
          'border-radius': '12px',
          padding: '1.5rem',
          'box-shadow': '0 12px 40px rgba(0, 0, 0, 0.35)',
        }}
      >
        <h3 style={{ margin: '0 0 0.5rem 0', 'font-size': '1.25rem', color: 'var(--color-text)' }}>
          Updated Terms &amp; Risk Disclosure
        </h3>
        <p style={{ margin: '0 0 1rem 0', 'font-size': '0.875rem', color: 'var(--color-text-secondary)' }}>
          Please review and accept the latest Terms of Service &amp; Risk Disclosure before accessing your EnvoyTrade workspace.
        </p>

        <Show when={error()}>
          {(msg) => (
            <div
              role="alert"
              style={{
                background: 'rgba(229, 72, 77, 0.12)',
                border: '1px solid rgba(229, 72, 77, 0.3)',
                color: '#e5484d',
                padding: '0.65rem 0.85rem',
                'border-radius': '6px',
                'margin-bottom': '1rem',
                'font-size': '0.85rem',
              }}
            >
              {msg()}
            </div>
          )}
        </Show>

        <form onSubmit={handleSubmit} style={{ display: 'flex', 'flex-direction': 'column', gap: '1rem' }}>
          <ConsentNotice checked={acceptedTerms()} onChange={setAcceptedTerms} />

          <div style={{ display: 'flex', 'justify-content': 'flex-end', gap: '0.75rem' }}>
            <button
              type="button"
              onClick={() => void logout()}
              disabled={submitting()}
              style={{
                padding: '0.6rem 1rem',
                'border-radius': '6px',
                border: '1px solid var(--color-border)',
                background: 'transparent',
                color: 'var(--color-text-secondary)',
                cursor: 'pointer',
                'font-size': '0.875rem',
              }}
            >
              Sign Out
            </button>
            <button
              type="submit"
              disabled={submitting()}
              style={{
                display: 'inline-flex',
                'align-items': 'center',
                gap: '0.45rem',
                padding: '0.6rem 1.1rem',
                'border-radius': '6px',
                border: 'none',
                background: 'var(--color-accent)',
                color: '#04140f',
                'font-weight': '600',
                cursor: submitting() ? 'default' : 'pointer',
                opacity: submitting() ? 0.75 : 1,
                'font-size': '0.875rem',
              }}
            >
              <Show when={submitting()}>
                <span style={{ width: '16px', height: '16px', display: 'inline-flex' }}>
                  <SyncIcon spinning />
                </span>
              </Show>
              Accept &amp; Continue
            </button>
          </div>
        </form>
      </div>
    </div>
  )
}
