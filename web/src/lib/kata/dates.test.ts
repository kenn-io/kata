import { expect, it } from 'vitest'
import { formatDateTime, formatDay } from './dates'

it('keeps an invalid calendar date as written', () => {
  expect(formatDay('2026-02-30')).toBe('2026-02-30')
})

it('adds the local time to a moment and keeps an unreadable one as written', () => {
  expect(formatDateTime('2026-12-18T09:05:00Z')).toMatch(/^Dec 1[78], \d{1,2}:05/)
  expect(formatDateTime('not a time')).toBe('not a time')
})
