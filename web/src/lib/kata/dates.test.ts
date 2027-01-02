import { expect, it } from 'vitest'
import { formatDateTime, formatDay } from './dates'

it('keeps an invalid calendar date as written', () => {
  expect(formatDay('2026-02-30')).toBe('2026-02-30')
})

it('adds the local time to a moment and keeps an unreadable one as written', () => {
  const moment = '2026-12-18T09:05:00Z'
  const time = new Date(moment).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' })
  expect(formatDateTime(moment)).toBe(`${formatDay(moment)}, ${time}`)
  expect(formatDateTime('not a time')).toBe('not a time')
})
