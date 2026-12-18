import { expect, it } from 'vitest'

import { runStatus } from './format'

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
