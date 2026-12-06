import { describe, expect, test } from 'bun:test'

import { mergedRows } from '../src/hooks/useDashboardData'
import type { OverviewSource } from '../src/types/api'

const source = (points: OverviewSource['timeseries']): OverviewSource => ({
  source: 'default',
  daily: { total_requests: 0, total_success: 0, success_rate: 0 },
  timeseries: points,
})

describe('merged overview rows', () => {
  test('orders repeated DST-hour slots by absolute time', () => {
    const rows = mergedRows([
      source([
        {
          time: '02:05',
          ts: '2026-10-25T02:05:00+01:00',
          success_rate: 100,
          total_requests: 1,
          success_count: 1,
        },
        {
          time: '02:55',
          ts: '2026-10-25T02:55:00+02:00',
          success_rate: 100,
          total_requests: 1,
          success_count: 1,
        },
      ]),
    ])
    expect(rows.map((row) => row.ts)).toEqual([
      '2026-10-25T02:55:00+02:00',
      '2026-10-25T02:05:00+01:00',
    ])
  })
})
