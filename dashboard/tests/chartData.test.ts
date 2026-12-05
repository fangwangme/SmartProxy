import { describe, expect, test } from 'bun:test'

import { hasTraffic } from '../src/utils/chartData'
import type { ChartRow } from '../src/types/api'

const row = (requests: number): ChartRow => ({
  time: '00:00',
  ts: '2026-09-05T00:00:00+08:00',
  bySource: {
    default: {
      successRate: requests === 0 ? null : 100,
      totalRequests: requests,
      successCount: requests,
    },
  },
})

describe('zero-traffic empty state', () => {
  test('a full day of empty slots counts as no traffic', () => {
    expect(hasTraffic([row(0), row(0)])).toBe(false)
  })

  test('one busy slot means the chart has data', () => {
    expect(hasTraffic([row(0), row(1)])).toBe(true)
  })
})
