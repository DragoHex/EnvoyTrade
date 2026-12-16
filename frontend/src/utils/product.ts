/**
 * Normalizes broker-native product codes (Dhan MARGIN/INTRADAY, Angel One CARRYFORWARD/DELIVERY, etc.)
 * to EnvoyTrade's canonical MIS / NRML / CNC product codes.
 */
export function normalizeProductCode(product?: string): string {
  const norm = (product ?? '').trim().toUpperCase()
  if (!norm) return ''
  switch (norm) {
    case 'MIS':
    case 'INTRADAY':
    case 'INTRA':
      return 'MIS'
    case 'NRML':
    case 'MARGIN':
    case 'NORMAL':
    case 'CARRYFORWARD':
      return 'NRML'
    case 'CNC':
    case 'DELIVERY':
      return 'CNC'
    default:
      return norm
  }
}

/**
 * Normalizes a product MTM breakdown map into canonical keys (excluding CNC)
 * and sums colliding broker-native aliases (e.g. MARGIN + NRML -> NRML).
 */
export function normalizeMtmBreakdown(
  breakdown?: Record<string, number | string>
): Record<string, number> {
  const out: Record<string, number> = {}
  if (!breakdown) return out

  for (const [rawProd, rawVal] of Object.entries(breakdown)) {
    const prod = normalizeProductCode(rawProd) || 'NRML'
    if (prod === 'CNC') continue
    const num = typeof rawVal === 'number' ? rawVal : Number(rawVal)
    const safeNum = Number.isNaN(num) ? 0 : num
    out[prod] = (out[prod] ?? 0) + safeNum
  }

  return out
}
