import { expect, it } from 'vitest'

import { runStatus, scheduleText } from './format'

it('names a stale running run and gives it the stale dot', () => {
  const stale = { basis: 'default', stale: true, stale_at: '2026-12-18T10:00:00Z' } as const
  expect(runStatus({ status: 'running', staleness: stale })).toEqual({
    label: 'running · stale',
    dot: 'stale',
  })
  expect(runStatus({ status: 'running', staleness: { ...stale, stale: false } })).toEqual({
    label: 'running',
    dot: 'working',
  })
  expect(runStatus({ status: 'running' })).toEqual({ label: 'running', dot: 'working' })
})

it('keeps the error tone for failed runs alone', () => {
  expect(runStatus({ status: 'failed' }).dot).toBe('unclean')
  for (const status of ['skipped', 'cancelled', 'unknown']) {
    expect(runStatus({ status }).dot).toBe('quiet')
  }
  expect(runStatus({ status: 'succeeded' }).dot).toBe('idle')
})

it('names the timezone of a schedule, and leaves UTC unmarked', () => {
  expect(scheduleText({ kind: 'cron', cron: '0 9 * * *', timezone: 'America/Denver' })).toBe(
    '0 9 * * * (America/Denver)',
  )
  expect(scheduleText({ kind: 'cron', cron: '0 9 * * *', timezone: 'UTC' })).toBe('0 9 * * *')
  expect(scheduleText({ kind: 'cron', cron: '0 9 * * *' })).toBe('0 9 * * *')
})

it('says how long before its due date an issue-deadline job fires', () => {
  const deadline = { kind: 'issue-deadline' }
  expect(scheduleText(deadline)).toBe('Issue deadline')
  expect(scheduleText({ ...deadline, lead_seconds: 0 })).toBe('Issue deadline')
  expect(scheduleText({ ...deadline, lead_seconds: 86400 })).toBe('Issue deadline, 1 day before')
  expect(scheduleText({ ...deadline, lead_seconds: 172800 })).toBe('Issue deadline, 2 days before')
  expect(scheduleText({ ...deadline, lead_seconds: 7200 })).toBe('Issue deadline, 2 hours before')
  expect(scheduleText({ ...deadline, lead_seconds: 5400 })).toBe(
    'Issue deadline, 90 minutes before',
  )
  expect(scheduleText({ ...deadline, lead_seconds: 45 })).toBe('Issue deadline, 45 seconds before')
  expect(scheduleText({ ...deadline, lead_seconds: 3600, timezone: 'America/Denver' })).toBe(
    'Issue deadline, 1 hour before (America/Denver)',
  )
})

it('shows a once time in its own zone, falling back to the raw time for an unknown zone', () => {
  const at = '2026-12-18T16:30:00Z'
  expect(scheduleText({ kind: 'once', at, timezone: 'America/Denver' })).toBe(
    'Once at 2026-12-18 09:30 (America/Denver)',
  )
  expect(scheduleText({ kind: 'once', at })).toBe('Once at 2026-12-18 16:30 UTC')
  expect(scheduleText({ kind: 'once', at, timezone: 'UTC' })).toBe('Once at 2026-12-18 16:30 UTC')
  expect(scheduleText({ kind: 'once', at: '2026-12-18T09:00:00+05:30' })).toBe(
    'Once at 2026-12-18 03:30 UTC',
  )
  expect(scheduleText({ kind: 'once', at, timezone: 'Not/AZone' })).toBe(
    'Once at 2026-12-18T16:30:00Z (Not/AZone)',
  )
  expect(scheduleText({ kind: 'once', at: 'next tuesday' })).toBe('Once at next tuesday')
  expect(scheduleText({ kind: 'once' })).toBe('Once')
})
