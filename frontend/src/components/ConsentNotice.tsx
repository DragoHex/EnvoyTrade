import { createSignal, Show } from 'solid-js'

export const CURRENT_CONSENT_VERSION = '2026-12-22.v1'

interface ConsentNoticeProps {
  checked: boolean
  onChange: (checked: boolean) => void
}

export function ConsentNotice(props: ConsentNoticeProps) {
  const [expanded, setExpanded] = createSignal(false)

  return (
    <div
      style={{
        display: 'flex',
        'flex-direction': 'column',
        gap: '0.5rem',
        padding: '0.75rem',
        'border-radius': '6px',
        border: '1px solid var(--color-border)',
        background: 'var(--color-bg)',
        'font-size': '0.82rem',
        'line-height': '1.45',
      }}
    >
      <label
        style={{
          display: 'flex',
          'align-items': 'flex-start',
          gap: '0.55rem',
          cursor: 'pointer',
          color: 'var(--color-text)',
        }}
      >
        <input
          type="checkbox"
          checked={props.checked}
          onChange={(e) => props.onChange(e.currentTarget.checked)}
          style={{
            'margin-top': '0.2rem',
            width: '15px',
            height: '15px',
            'accent-color': 'var(--color-accent)',
            cursor: 'pointer',
            'flex-shrink': '0',
          }}
        />
        <span>
          I agree to the <strong>Terms of Service &amp; Risk Disclosure</strong>, confirm I am a
          tech-savvy retail client operating my own trading logic via a dedicated Static IP,
          understand EnvoyTrade is purely a technology platform (not SEBI-registered), and accept
          sole responsibility for all trades.
        </span>
      </label>

      <div>
        <button
          type="button"
          onClick={() => setExpanded((v) => !v)}
          style={{
            background: 'transparent',
            border: 'none',
            padding: 0,
            color: 'var(--color-accent)',
            cursor: 'pointer',
            'font-size': '0.8rem',
            'text-decoration': 'underline',
          }}
        >
          {expanded() ? 'Hide full Terms & Risk Disclosure' : 'Read full Terms & Risk Disclosure'}
        </button>
      </div>

      <Show when={expanded()}>
        <div
          style={{
            'max-height': '200px',
            'overflow-y': 'auto',
            padding: '0.65rem 0.75rem',
            'border-radius': '6px',
            border: '1px solid var(--color-border)',
            background: 'var(--color-surface)',
            color: 'var(--color-text-secondary)',
            'font-size': '0.78rem',
            'line-height': '1.5',
            display: 'flex',
            'flex-direction': 'column',
            gap: '0.55rem',
          }}
        >
          <p style={{ margin: 0, color: 'var(--color-text)', 'font-weight': '600' }}>
            EnvoyTrade Terms of Service &amp; Risk Disclosure ({CURRENT_CONSENT_VERSION})
          </p>
          <p style={{ margin: 0 }}>
            <strong>1. Nature of Platform &amp; Non-SEBI Registration:</strong> EnvoyTrade is
            strictly a technology platform for order replication across user-authorized brokerage
            accounts. It is not registered with SEBI, does not provide investment advice, and does
            not guarantee any return or trading outcome.
          </p>
          <p style={{ margin: 0 }}>
            <strong>2. Self-Developed Logic &amp; Static IP:</strong> You confirm that you are a
            tech-savvy retail client who develops and controls your own trading logic using your
            own programming/technical knowledge, hosts and operates the logic at your own end via a
            dedicated Static IP rather than relying on third-party vendor strategies.
          </p>
          <p style={{ margin: 0 }}>
            <strong>3. Risk of Loss &amp; Sole Responsibility:</strong> Trading in securities
            carries substantial risk of loss. Automated replication is subject to API, network,
            slippage, and margin risks. You are solely responsible for all trades and positions.
          </p>
          <p style={{ margin: 0 }}>
            <strong>4. Waiver of Exchange Investor Grievance Recourse:</strong> You waive any
            recourse to the Stock Exchange&apos;s Investor Grievance mechanism for losses arising
            from your algorithm logic, replication settings, or self-directed trading decisions.
          </p>
        </div>
      </Show>
    </div>
  )
}
