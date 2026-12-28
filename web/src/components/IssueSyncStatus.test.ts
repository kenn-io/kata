import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { setGeneratedFetch } from '../lib/api/client'
import IssueSyncStatus from './IssueSyncStatus.svelte'

const lastError = 'GET /repos/acme/website: 401 Bad credentials'
const props = { projectID: 7, projectName: 'website' }

function daemon(fields: () => object) {
  return vi.fn<typeof fetch>(async () =>
    Response.json({
      status: { provider: 'github', enabled: true, state: 'enabled', ...fields() },
    }),
  )
}

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  vi.useRealTimers()
})

describe('IssueSyncStatus', () => {
  it('shows the failure, its error, and the last sync until the sync works again', async () => {
    let failing = true
    const lastSuccess = '2026-10-01T12:00:00Z'
    const fetch = daemon(() => ({
      last_success_at: lastSuccess,
      ...(failing ? { last_error: lastError } : {}),
    }))
    setGeneratedFetch(fetch)
    const view = render(IssueSyncStatus, { props })
    await fireEvent.click(await screen.findByRole('button', { name: /GitHub sync failed/ }))
    const panel = screen.getByRole('dialog', { name: 'GitHub sync' })
    expect(panel.textContent).toContain(lastError)
    expect(panel.querySelector('time')?.getAttribute('datetime')).toBe(lastSuccess)

    failing = false
    fetch.mockClear()
    await view.rerender({ ...props, refreshGeneration: 1 })
    await waitFor(() => expect(screen.queryByRole('button', { name: /sync failed/ })).toBeNull())
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(fetch).toHaveBeenCalledTimes(1)
  })

  it('keeps the age of the last sync current while the panel stays open', async () => {
    vi.useFakeTimers()
    const lastSuccess = new Date(Date.now() - 5 * 60_000).toISOString()
    setGeneratedFetch(daemon(() => ({ last_success_at: lastSuccess, last_error: lastError })))
    render(IssueSyncStatus, { props })
    await vi.advanceTimersByTimeAsync(0)
    await fireEvent.click(screen.getByRole('button', { name: /GitHub sync failed/ }))
    expect(screen.getByText('5m ago')).not.toBeNull()
    await vi.advanceTimersByTimeAsync(60 * 60_000)
    expect(screen.getByText('1h ago')).not.toBeNull()
  })

  it('says when the sync has never worked', async () => {
    setGeneratedFetch(daemon(() => ({ last_error: lastError })))
    render(IssueSyncStatus, { props })
    await fireEvent.click(await screen.findByRole('button', { name: /GitHub sync failed/ }))
    expect(screen.getByRole('dialog', { name: 'GitHub sync' }).textContent).toContain('Never')
  })
})
