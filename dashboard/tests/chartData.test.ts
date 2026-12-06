import { describe, expect, test } from 'bun:test'

import { computeTicks, hasTraffic } from '../src/utils/chartData'
import type { ChartRow } from '../src/types/api'

const row = (requests: number): ChartRow => ({
  time: '00:00',
  ts: '2026-09-05T00:00:00+08:00',
  epochMs: Date.parse('2026-09-05T00:00:00+08:00'),
  bySource: {
    default: {
      successRate: requests === 0 ? null : 100,
      totalRequests: requests,
      successCount: requests,
    },
  },
})

describe('chart X axis across a DST fall-back', () => {
  test('ticks are unique absolute timestamps even when local time repeats', () => {
    const slot = (time: string, ts: string): ChartRow => ({
      time,
      ts,
      epochMs: Date.parse(ts),
      bySource: {},
    })
    const rows = [
      slot('00:00', '2026-11-01T00:00:00-04:00'),
      slot('01:00', '2026-11-01T01:00:00-04:00'),
      slot('01:05', '2026-11-01T01:05:00-04:00'),
      slot('01:00', '2026-11-01T01:00:00-05:00'),
      slot('01:05', '2026-11-01T01:05:00-05:00'),
    ]

    const ticks = computeTicks(rows)

    expect(ticks).toEqual([
      '2026-11-01T00:00:00-04:00',
      '2026-11-01T01:00:00-04:00',
      '2026-11-01T01:00:00-05:00',
    ])
    expect(new Set(ticks).size).toBe(ticks.length)
  })
})

describe('zero-traffic empty state', () => {
  test('a full day of empty slots counts as no traffic', () => {
    expect(hasTraffic([row(0), row(0)])).toBe(false)
  })

  test('one busy slot means the chart has data', () => {
    expect(hasTraffic([row(0), row(1)])).toBe(true)
  })
})
