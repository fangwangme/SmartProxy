import { afterEach, describe, expect, test } from 'bun:test'

import {
  currentMinutes,
  recordServerTime,
  resetServerClockForTest,
  serverNowMinutes,
  serverToday,
} from '../src/utils/serverClock'

const originalNow = Date.now

afterEach(() => {
  Date.now = originalNow
  resetServerClockForTest()
})

describe('server clock', () => {
  test('uses the server timezone rather than the viewer timezone', () => {
    Date.now = () => Date.parse('2026-09-04T16:00:00Z')
    recordServerTime('2026-09-05T00:00:00+08:00')
    expect(serverToday()).toBe('2026-09-05')
    expect(serverNowMinutes()).toBe(0)
  })

  test('advances across server midnight after the last response', () => {
    let now = Date.parse('2026-09-04T15:59:00Z')
    Date.now = () => now
    recordServerTime('2026-09-04T23:59:00+08:00')
    now += 2 * 60_000
    expect(serverToday()).toBe('2026-09-05')
    expect(serverNowMinutes()).toBe(1)
  })
})

describe('clock fallback', () => {
  test('uses the viewer clock when no server time was recorded', () => {
    const local = new Date(2026, 8, 5, 13, 45)
    expect(currentMinutes(null, local)).toBe(13 * 60 + 45)
  })

  test('uses the server minute-of-day when known', () => {
    expect(currentMinutes(0)).toBe(0)
  })
})
