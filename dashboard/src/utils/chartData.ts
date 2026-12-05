import type { ChartRow } from '../types/api'

/** Whether any slot in the selection saw traffic at all. */
export const hasTraffic = (rows: ChartRow[]): boolean =>
  rows.some((row) =>
    Object.values(row.bySource).some((point) => point.totalRequests > 0),
  )
