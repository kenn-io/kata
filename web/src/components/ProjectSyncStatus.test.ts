import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { formatTimestamp } from '@kenn-io/kit-ui/utils/time'
import { setGeneratedFetch } from '../lib/api/client'
import ProjectSyncStatus from './ProjectSyncStatus.svelte'
import { requestURL } from '../test/fetch'

const projectUID = '01J00000000000000000000002'
function statusBody(projectID = 7, uid = projectUID, pending = 2, failed = true) {
  return {
    statuses: [
      {
        project_id: projectID,
        project_uid: uid,
        project_name: "spoke project’s'",
        role: 'spoke',
        enabled: true,
        hub_url: 'https://daemon.example',
        pending_push_count: pending,
        last_successful_sync_at: '2026-10-01T12:00:00Z',
        credential_status: 'live',
        has_sync_error: failed,
        embedding: {
          state: 'reused',
          artifact_limit: 32,
          limited: true,
          producer: {
            producer_instance_uid: '01J00000000000000000000003',
            recipe: { model: 'example-model', dimensions: 2 },
          },
          artifacts: [{ state: 'generated' }, { state: 'reused' }, { state: 'stored_unindexed' }],
        },
      },
    ],
  }
}

function response(projectID = 7, uid = projectUID, pending = 2, failed = true): Response {
  return Response.json(statusBody(projectID, uid, pending, failed))
}

const nextAttempt = new Date(Date.now() + 10 * 60_000).toISOString()
function heldBody(
  pending: number,
  failed: boolean,
  reason = 'refused',
  httpStatus = 401,
  at = nextAttempt,
) {
  const body = statusBody(7, projectUID, pending, failed)
  Object.assign(body.statuses[0]!, {
    sync_retry: { reason, http_status: httpStatus, failures: 2, next_attempt_at: at },
  })
  return body
}

async function openSync(name: RegExp = /Sync failed/) {
  await fireEvent.click(await screen.findByRole('button', { name }))
}

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.useRealTimers()
  vi.restoreAllMocks()
})

describe('ProjectSyncStatus', () => {
  it('opens the failed sync chip to show waiting changes and a quoted recovery command', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText } })
    setGeneratedFetch(vi.fn().mockResolvedValueOnce(response()))
    render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    await openSync()
    expect(screen.getByText('Sync failed · 2 changes waiting')).not.toBeNull()
    expect(screen.getByText('Syncs with daemon.example')).not.toBeNull()
    expect(
      screen.getByText('Connect the Kata CLI to this daemon with your own credential, then run:'),
    ).not.toBeNull()
    expect(
      screen.getByText('For a remote daemon, select it with its --daemon profile or KATA_SERVER.'),
    ).not.toBeNull()
    expect(
      screen.getByText(
        'Project readers need daemon API 0.49.0 or later; owners can use older daemons.',
      ),
    ).not.toBeNull()
    expect(screen.getByRole('button', { name: /^Copy Bash\/Zsh command:/ })).not.toBeNull()
    await fireEvent.click(screen.getByRole('radio', { name: 'PowerShell' }))
    await fireEvent.click(screen.getByRole('button', { name: /^Copy PowerShell command:/ }))
    expect(writeText).toHaveBeenCalledWith("kata federation status --project 'spoke project’’s'''")
    expect(screen.getByText('1 generated · 1 reused · 1 without index')).not.toBeNull()
    expect(screen.getByText('3 of 32 embeddings, limited')).not.toBeNull()
    expect(screen.getByText('example-model, 2 dimensions')).not.toBeNull()
  })

  // An unavailable hub pauses only downloads; uploads may still go out.
  it.each([
    ['refused', 401, 'Hub refused the credential, next attempt'],
    ['unavailable', 429, 'Hub busy or unavailable, next download attempt'],
    ['unavailable', 0, 'No answer from hub, next download attempt'],
    ['relay_cross_project_links', 409, 'Relay hub refused cross-project links, next attempt'],
  ])('says why a %s sync (HTTP %i) is held and when it tries again', async (reason, code, text) => {
    setGeneratedFetch(vi.fn().mockResolvedValueOnce(Response.json(heldBody(2, true, reason, code))))
    render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    await openSync()
    expect(screen.getByText('Sync failed · 2 changes waiting')).not.toBeNull()
    expect(screen.getByText(`${text} ${formatTimestamp(nextAttempt)}`)).not.toBeNull()
  })

  it('flags a held sync with nothing waiting as delayed until the hold ends', async () => {
    setGeneratedFetch(
      vi
        .fn()
        .mockResolvedValueOnce(Response.json(heldBody(0, false, 'unavailable', 0)))
        .mockResolvedValueOnce(response(7, projectUID, 0, false)),
    )
    render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    const button = await screen.findByRole('button', { name: 'Sync delayed' })
    expect(button.querySelector('svg.lucide-triangle-alert')).not.toBeNull()
    await openSync(/^Sync delayed$/)
    expect(
      screen.getByText(`No answer from hub, next download attempt ${formatTimestamp(nextAttempt)}`),
    ).not.toBeNull()
    // A narrow screen wraps before the date, never between the date and time.
    expect(document.querySelector('.sync-retry')?.textContent).toContain(
      formatTimestamp(nextAttempt).replaceAll(' ', '\u00a0'),
    )
    expect(screen.queryByText(/Connect the Kata CLI/)).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    await screen.findByRole('button', { name: 'No changes to send' })
    expect(screen.queryByText(/Sync delayed/)).toBeNull()
    expect(screen.queryByText(/attempt/)).toBeNull()
  })

  it('marks a held sync whose attempt time has passed as retry due', async () => {
    const past = new Date(Date.now() - 60_000).toISOString()
    setGeneratedFetch(
      vi.fn().mockResolvedValueOnce(Response.json(heldBody(2, true, 'unavailable', 429, past))),
    )
    render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    await openSync()
    expect(screen.getByText('Hub busy or unavailable, retry due')).not.toBeNull()
    expect(screen.queryByText(/attempt/)).toBeNull()
  })

  it('says a held sync with changes waiting is delayed', async () => {
    setGeneratedFetch(vi.fn().mockResolvedValueOnce(Response.json(heldBody(2, false))))
    render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    await openSync(/^2 to sync$/)
    expect(screen.getByText('Sync delayed · 2 changes waiting')).not.toBeNull()
  })

  it('promises no next attempt while sync is disabled', async () => {
    const body = heldBody(3, false)
    body.statuses[0]!.enabled = false
    setGeneratedFetch(vi.fn().mockResolvedValueOnce(Response.json(body)))
    render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    await openSync(/^Sync disabled$/)
    expect(screen.getByText('Sync disabled · 3 changes waiting')).not.toBeNull()
    expect(screen.queryByText(/attempt/)).toBeNull()
  })

  it('says there are no changes to send when nothing is waiting', async () => {
    setGeneratedFetch(vi.fn().mockResolvedValueOnce(response(7, projectUID, 0, false)))
    render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    await openSync(/^No changes to send$/)
    expect(screen.getByRole('dialog', { name: 'Project sync' }).textContent).toContain(
      'No changes to send',
    )
  })

  it('says how long ago the last sync finished', async () => {
    const result = statusBody()
    result.statuses[0]!.last_successful_sync_at = new Date(Date.now() - 12 * 60_000).toISOString()
    setGeneratedFetch(vi.fn().mockResolvedValueOnce(Response.json(result)))
    render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    await openSync()
    expect(screen.getByText('12m ago')).not.toBeNull()
  })

  it('shows an unavailable status for an unknown role and recovers on refresh', async () => {
    const result = statusBody()
    result.statuses[0]!.role = 'unknown'
    setGeneratedFetch(
      vi.fn().mockResolvedValueOnce(Response.json(result)).mockResolvedValueOnce(response()),
    )
    render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    await openSync(/^Sync status unavailable$/)
    expect(screen.getByText('Sync status unavailable. Refresh to try again.')).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    await screen.findByText('Sync failed · 2 changes waiting')
  })

  it.each(['empty', 'standalone'])('closes an open panel when refresh finds %s', async (kind) => {
    const result = statusBody()
    result.statuses[0]!.role = 'standalone'
    result.statuses[0]!.enabled = false
    const fetcher = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(response())
      .mockResolvedValueOnce(Response.json(kind === 'empty' ? { statuses: [] } : result))
      .mockResolvedValueOnce(response())
    setGeneratedFetch(fetcher)
    const view = render(ProjectSyncStatus, {
      props: { projectID: 7, projectUID, refreshGeneration: 0 },
    })
    await openSync()
    await view.rerender({ projectID: 7, projectUID, refreshGeneration: 1 })
    await waitFor(() => expect(screen.queryByRole('button')).toBeNull())
    expect(screen.queryByRole('dialog')).toBeNull()
    await view.rerender({ projectID: 7, projectUID, refreshGeneration: 2 })
    await screen.findByRole('button', { name: 'Sync failed' })
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('keeps waiting changes visible when an open panel refreshes to disabled', async () => {
    const result = statusBody(7, projectUID, 3, false)
    result.statuses[0]!.enabled = false
    setGeneratedFetch(
      vi.fn().mockResolvedValueOnce(response()).mockResolvedValueOnce(Response.json(result)),
    )
    const view = render(ProjectSyncStatus, {
      props: { projectID: 7, projectUID, refreshGeneration: 0 },
    })
    await openSync()
    await view.rerender({ projectID: 7, projectUID, refreshGeneration: 1 })
    await screen.findByText('Sync disabled · 3 changes waiting')
    expect(screen.getByRole('button', { name: 'Sync disabled' })).not.toBeNull()
  })

  it('shows a warning tone for waiting changes', async () => {
    const result = statusBody()
    result.statuses[0]!.has_sync_error = false
    setGeneratedFetch(vi.fn().mockResolvedValueOnce(Response.json(result)))
    render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    const button = await screen.findByRole('button', { name: '2 to sync' })
    expect(button.querySelector('svg.lucide-triangle-alert')).not.toBeNull()
  })

  it('shows one command when both shells match', async () => {
    const result = statusBody()
    result.statuses[0]!.project_name = 'spoke-project'
    setGeneratedFetch(vi.fn().mockResolvedValueOnce(Response.json(result)))
    render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    await openSync()
    expect(screen.getByRole('button', { name: /^Copy command:/ })).not.toBeNull()
    expect(screen.queryByRole('radiogroup', { name: 'Shell' })).toBeNull()
  })

  it.each(['network', 'body', '503', 'mismatch'])(
    'clears status after %s and retries on the next cycle',
    async (failure) => {
      const fetcher = vi.fn().mockResolvedValueOnce(response())
      if (failure === 'network') fetcher.mockRejectedValueOnce(new TypeError('network failure'))
      else if (failure === 'body')
        fetcher.mockResolvedValueOnce(
          new Response(
            new ReadableStream({
              start(controller) {
                controller.error(new TypeError('body read failed'))
              },
            }),
            { status: 200 },
          ),
        )
      else if (failure === 'mismatch') fetcher.mockResolvedValueOnce(response(9))
      else fetcher.mockResolvedValueOnce(new Response('', { status: Number(failure) }))
      setGeneratedFetch(fetcher.mockResolvedValueOnce(response()))
      const view = render(ProjectSyncStatus, {
        props: { projectID: 7, projectUID, refreshGeneration: 0 },
      })
      await openSync()
      await view.rerender({ projectID: 7, projectUID, refreshGeneration: 1 })
      await screen.findByText('Sync status unavailable. Refresh to try again.')
      expect(screen.queryByText('1 generated · 1 reused · 1 without index')).toBeNull()
      await view.rerender({ projectID: 7, projectUID, refreshGeneration: 2 })
      await screen.findByText('Sync failed · 2 changes waiting')
      expect(fetcher).toHaveBeenCalledTimes(3)
    },
  )

  it.each(['initial', 'manual'])('coalesces cycles while a %s read is in flight', async (kind) => {
    let finish!: (result: Response) => void
    const fetcher = vi.fn()
    if (kind !== 'initial') fetcher.mockResolvedValueOnce(response())
    fetcher
      .mockImplementationOnce(
        () =>
          new Promise<Response>((resolve) => {
            finish = resolve
          }),
      )
      .mockResolvedValueOnce(response(7, projectUID, 0, false))
    setGeneratedFetch(fetcher)
    const view = render(ProjectSyncStatus, {
      props: { projectID: 7, projectUID, refreshGeneration: 0 },
    })
    if (kind !== 'initial') {
      await openSync()
      if (kind === 'manual') await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
      else await view.rerender({ projectID: 7, projectUID, refreshGeneration: 1 })
    }
    await waitFor(() => expect(finish).toBeDefined())
    await view.rerender({ projectID: 7, projectUID, refreshGeneration: 3 })
    await view.rerender({ projectID: 7, projectUID, refreshGeneration: 4 })
    finish(response())
    await screen.findByRole('button', { name: 'No changes to send' })
    expect(fetcher).toHaveBeenCalledTimes(kind === 'initial' ? 2 : 3)
  })

  it('keeps the unavailable message during a background retry', async () => {
    const fetcher = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(new Response('', { status: 503 }))
      .mockImplementationOnce(() => new Promise(() => {}))
    setGeneratedFetch(fetcher)
    const view = render(ProjectSyncStatus, {
      props: { projectID: 7, projectUID, refreshGeneration: 0 },
    })
    await openSync(/Sync status unavailable/)
    await view.rerender({ projectID: 7, projectUID, refreshGeneration: 1 })
    expect(screen.getByText('Sync status unavailable. Refresh to try again.')).not.toBeNull()
  })

  it('replaces a stalled read on manual refresh and ignores its late result', async () => {
    let resolveOld!: (value: Response) => void
    let oldSignal: AbortSignal | undefined
    const fetcher = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(response())
      .mockImplementationOnce((_url, init) => {
        oldSignal = init?.signal ?? undefined
        return new Promise<Response>((resolve) => {
          resolveOld = resolve
        })
      })
      .mockResolvedValueOnce(response(7, projectUID, 0, false))
    setGeneratedFetch(fetcher)
    const view = render(ProjectSyncStatus, {
      props: { projectID: 7, projectUID, refreshGeneration: 0 },
    })
    await openSync()
    await view.rerender({ projectID: 7, projectUID, refreshGeneration: 1 })
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    await screen.findByRole('button', { name: 'No changes to send' })
    expect(oldSignal?.aborted).toBe(true)
    resolveOld(response())
    await new Promise((resolve) => setTimeout(resolve, 0))
    expect(screen.getByRole('button', { name: 'No changes to send' })).not.toBeNull()
  })

  it('clears sensitive details when a denied response body stalls, then retries', async () => {
    let closeBody!: () => void
    const body = new ReadableStream({
      start(controller) {
        closeBody = () => controller.close()
      },
    })
    const fetcher = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(response())
      .mockResolvedValueOnce(new Response(body, { status: 403 }))
      .mockResolvedValueOnce(response())
    setGeneratedFetch(fetcher)
    const view = render(ProjectSyncStatus, {
      props: { projectID: 7, projectUID, refreshGeneration: 0 },
    })
    await openSync()
    await view.rerender({ projectID: 7, projectUID, refreshGeneration: 1 })
    await screen.findByText('Loading sync status…')
    expect(screen.queryByText('1 generated · 1 reused · 1 without index')).toBeNull()
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Refresh' }).disabled).toBe(true)
    closeBody()
    await screen.findByText('Sync status unavailable. Refresh to try again.')
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    await screen.findByText('Sync failed · 2 changes waiting')
  })

  it('waits until visible for its initial read', async () => {
    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true)
    const fetcher = vi.fn(async () => response())
    setGeneratedFetch(fetcher)
    const view = render(ProjectSyncStatus, {
      props: { projectID: 7, projectUID, refreshGeneration: 0 },
    })
    expect(fetcher).not.toHaveBeenCalled()
    expect(screen.queryByRole('button')).toBeNull()
    hidden.mockReturnValue(false)
    await view.rerender({ projectID: 7, projectUID, refreshGeneration: 1 })
    await screen.findByRole('button', { name: 'Sync failed' })
  })

  it('retries after a stalled read reaches its timeout', async () => {
    let signal: AbortSignal | undefined
    const fetcher = vi
      .fn<typeof fetch>()
      .mockImplementationOnce((_url, init) => {
        signal = init?.signal ?? undefined
        return new Promise<Response>(() => {})
      })
      .mockResolvedValueOnce(response())
    setGeneratedFetch(fetcher)
    vi.useFakeTimers()
    const view = render(ProjectSyncStatus, {
      props: { projectID: 7, projectUID, refreshGeneration: 0 },
    })
    await vi.advanceTimersByTimeAsync(0)
    await view.rerender({ projectID: 7, projectUID, refreshGeneration: 1 })
    expect(signal?.aborted).toBe(false)
    await vi.advanceTimersByTimeAsync(120_000)
    expect(signal?.aborted).toBe(true)
    expect(screen.getByRole('button', { name: 'Sync failed' })).not.toBeNull()
  })

  it('lets a read finish while hidden and refreshes when visible again', async () => {
    let finish!: (value: Response) => void
    let signal: AbortSignal | undefined
    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    const fetcher = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(response())
      .mockImplementationOnce((_url, init) => {
        signal = init?.signal ?? undefined
        return new Promise<Response>((resolve) => {
          finish = resolve
        })
      })
      .mockResolvedValueOnce(response())
    setGeneratedFetch(fetcher)
    const view = render(ProjectSyncStatus, {
      props: { projectID: 7, projectUID, refreshGeneration: 0 },
    })
    await screen.findByRole('button', { name: 'Sync failed' })
    await view.rerender({ projectID: 7, projectUID, refreshGeneration: 1 })
    await view.rerender({ projectID: 7, projectUID, refreshGeneration: 2 })
    hidden.mockReturnValue(true)
    expect(signal?.aborted).toBe(false)
    finish(response(7, projectUID, 0, false))
    await screen.findByRole('button', { name: 'No changes to send' })
    expect(fetcher).toHaveBeenCalledTimes(2)
    hidden.mockReturnValue(false)
    await view.rerender({ projectID: 7, projectUID, refreshGeneration: 3 })
    await waitFor(() => expect(fetcher).toHaveBeenCalledTimes(3))
  })

  it('reads only the selected project without private errors', async () => {
    const fetcher = vi.fn<typeof fetch>(async () => response())
    setGeneratedFetch(fetcher)
    render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    await openSync()
    const url = new URL(requestURL(fetcher.mock.calls[0]![0]), 'https://daemon.example')
    expect(url.pathname).toBe('/api/v1/projects/7/federation/status')
    expect(url.searchParams.get('compact')).toBe('true')
    expect(url.searchParams.get('omit_errors')).toBe('true')
  })

  it('rejects stale project responses even when transport ignores cancellation', async () => {
    let resolveOld!: (value: Response) => void
    setGeneratedFetch(
      vi.fn((url) =>
        String(url).includes('/projects/7/')
          ? new Promise<Response>((resolve) => {
              resolveOld = resolve
            })
          : Promise.resolve(response(8, '01J00000000000000000000004')),
      ),
    )
    const view = render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    await waitFor(() => expect(resolveOld).toBeDefined())
    await view.rerender({ projectID: 8, projectUID: '01J00000000000000000000004' })
    await openSync()
    resolveOld(
      Response.json({
        statuses: [
          {
            project_id: 7,
            project_uid: projectUID,
            project_name: 'old-project',
            role: 'spoke',
            enabled: true,
            pending_push_count: 0,
            has_sync_error: false,
          },
        ],
      }),
    )
    await new Promise((resolve) => setTimeout(resolve, 0))
    expect(screen.getByRole('button', { name: 'Sync failed' })).not.toBeNull()
    expect(screen.queryByText('No changes to send')).toBeNull()
  })

  it('closes on Escape and returns focus to the chip', async () => {
    setGeneratedFetch(vi.fn().mockResolvedValueOnce(response()))
    render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    await openSync()
    expect(document.activeElement).toBe(screen.getByRole('dialog', { name: 'Project sync' }))
    await fireEvent.keyDown(document, { key: 'Escape' })
    expect(screen.queryByRole('dialog', { name: 'Project sync' })).toBeNull()
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Sync failed' }))
  })

  it('aborts an active read when authority removes the view', async () => {
    let signal: AbortSignal | undefined
    setGeneratedFetch(
      vi.fn<typeof fetch>((_url, init) => {
        signal = init?.signal ?? undefined
        return new Promise<Response>(() => {})
      }),
    )
    const view = render(ProjectSyncStatus, { props: { projectID: 7, projectUID } })
    await waitFor(() => expect(signal).toBeDefined())
    view.unmount()
    expect(signal?.aborted).toBe(true)
  })
})
