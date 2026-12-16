import { describe, expect, it } from 'vitest'
import { normalizeMtmBreakdown, normalizeProductCode } from './product'

describe('normalizeProductCode', () => {
  it('maps broker-native intraday variants to MIS', () => {
    expect(normalizeProductCode('MIS')).toBe('MIS')
    expect(normalizeProductCode('intraday')).toBe('MIS')
    expect(normalizeProductCode(' INTRA ')).toBe('MIS')
  })

  it('maps broker-native carryforward/margin variants to NRML', () => {
    expect(normalizeProductCode('NRML')).toBe('NRML')
    expect(normalizeProductCode('MARGIN')).toBe('NRML')
    expect(normalizeProductCode('carryforward')).toBe('NRML')
    expect(normalizeProductCode(' normal ')).toBe('NRML')
  })

  it('maps delivery variants to CNC and preserves other uppercase codes', () => {
    expect(normalizeProductCode('CNC')).toBe('CNC')
    expect(normalizeProductCode('delivery')).toBe('CNC')
    expect(normalizeProductCode('bfo')).toBe('BFO')
    expect(normalizeProductCode('mtf')).toBe('MTF')
  })

  it('returns empty string for empty/whitespace input', () => {
    expect(normalizeProductCode('')).toBe('')
    expect(normalizeProductCode('   ')).toBe('')
    expect(normalizeProductCode(undefined)).toBe('')
  })
})

describe('normalizeMtmBreakdown', () => {
  it('folds MARGIN and INTRADAY into NRML and MIS and sums colliding keys', () => {
    expect(
      normalizeMtmBreakdown({
        MARGIN: '400.50',
        NRML: 600,
        CARRYFORWARD: -100.5,
        INTRADAY: 250,
        mis: '50',
      })
    ).toEqual({
      NRML: 900,
      MIS: 300,
    })
  })

  it('drops CNC/DELIVERY and preserves non-zero derivative products', () => {
    expect(
      normalizeMtmBreakdown({
        CNC: 200,
        DELIVERY: 100,
        BFO: -50,
      })
    ).toEqual({
      BFO: -50,
    })
  })

  it('handles empty or undefined breakdown safely', () => {
    expect(normalizeMtmBreakdown(undefined)).toEqual({})
    expect(normalizeMtmBreakdown({})).toEqual({})
  })
})
