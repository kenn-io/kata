import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { setGeneratedFetch } from '../lib/api/client'
import IssueSyncStatus from './IssueSyncStatus.svelte'
import { requestURL } from '../test/fetch'

const lastError = 'GET /repos/acme/website: 401 Bad credentials'
const props = { projectID: 7, projectName: 'website' }

// Answers like the daemon: only the project's own provider has a status.
function daemon(provider: string, fields: () => object) {
  return vi.fn(async (input: RequestInfo | URL) => {
    const asked = requestURL(input).match(/issue-sync\/(\w+)\/status/)![1]
    return Response.json({
      status:
        asked === provider
          ? { provider, enabled: true, state: 'enabled', ...fields() }
          : { provider: asked, enabled: false, state: 'not_enabled' },
    })
  })
}

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

describe('IssueSyncStatus', () => {
  it('shows the failure, its error, and the last sync until the sync works again', async () => {
    let failing = true
    const lastSuccess = '2026-10-01T12:00:00Z'
    const fetch = daemon('github', () => ({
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

  it('names another provider and says when it has never synced', async () => {
    setGeneratedFetch(daemon('plane', () => ({ last_error: lastError })))
    render(IssueSyncStatus, { props })
    await fireEvent.click(await screen.findByRole('button', { name: /Plane sync failed/ }))
    expect(screen.getByRole('dialog', { name: 'Plane sync' }).textContent).toContain('Never')
  })

  it('asks only about GitHub again when the project has no issue sync', async () => {
    const fetch = daemon('none', () => ({}))
    setGeneratedFetch(fetch)
    const view = render(IssueSyncStatus, { props })
    await waitFor(() => expect(fetch).toHaveBeenCalledTimes(8))
    // Let the first read settle before the next one starts.
    await new Promise((resolve) => setTimeout(resolve))
    fetch.mockClear()
    await view.rerender({ ...props, refreshGeneration: 1 })
    await waitFor(() => expect(fetch).toHaveBeenCalledTimes(1))
    expect(requestURL(fetch.mock.calls[0]![0])).toContain('/issue-sync/github/status')
    expect(screen.queryByRole('button')).toBeNull()
  })
})
