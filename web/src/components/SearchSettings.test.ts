import { cleanup, fireEvent, render, screen } from '@testing-library/svelte'
import { afterEach, describe, expect, test, vi } from 'vitest'

import { setGeneratedFetch } from '../lib/api/client'
import type { LocalEmbeddingsStatus } from '../lib/api/generated'
import SearchSettings from './SearchSettings.svelte'
import { requestURL } from '../test/fetch'

function status(patch: Partial<LocalEmbeddingsStatus> = {}): LocalEmbeddingsStatus {
  return {
    provider: 'none',
    download_bytes: 290_000_000,
    ollama_available: false,
    can_change: true,
    ...patch,
  }
}

function renderSettings(
  props: {
    canAdministerDaemon?: boolean
    postFetch?: typeof fetch
    remoteHost?: string | undefined
  } = {},
) {
  return render(SearchSettings, {
    props: { canAdministerDaemon: true, writable: true, postFetch: fetch, ...props },
  })
}

async function settle(): Promise<void> {
  await vi.advanceTimersByTimeAsync(0)
}

describe('SearchSettings', () => {
  afterEach(() => {
    cleanup()
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
    vi.useRealTimers()
  })

  test('refreshes the setting on return to the page', async () => {
    vi.useFakeTimers()
    let current = status()
    const read = vi.fn(async () => Response.json(current))
    setGeneratedFetch(read)
    renderSettings()
    await settle()
    expect(screen.getByText('Off', { exact: true })).not.toBeNull()

    vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
    current = status({ provider: 'built_in' })
    document.dispatchEvent(new Event('visibilitychange'))
    await settle()
    expect(read).toHaveBeenCalledTimes(1)

    vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
    document.dispatchEvent(new Event('visibilitychange'))
    await settle()
    expect(screen.getByText('On', { exact: true })).not.toBeNull()

    vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
    document.dispatchEvent(new Event('visibilitychange'))
    current = status()
    vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
    document.dispatchEvent(new Event('visibilitychange'))
    await settle()
    expect(screen.getByText('Off', { exact: true })).not.toBeNull()

    current = status({ provider: 'built_in' })
    window.dispatchEvent(new Event('focus'))
    await settle()
    expect(screen.getByText('On', { exact: true })).not.toBeNull()
  })

  test('keeps the newer status when an earlier read finishes after returning', async () => {
    vi.useFakeTimers()
    let finishEarlier!: (response: Response) => void
    setGeneratedFetch(
      vi
        .fn<typeof fetch>()
        .mockImplementationOnce(
          () =>
            new Promise((resolve) => {
              finishEarlier = resolve
            }),
        )
        .mockResolvedValue(Response.json(status({ provider: 'built_in' }))),
    )
    renderSettings()
    await settle()
    window.dispatchEvent(new Event('focus'))
    await settle()
    expect(screen.getByText('On', { exact: true })).not.toBeNull()
    finishEarlier(Response.json(status()))
    await settle()
    expect(screen.getByText('On', { exact: true })).not.toBeNull()
  })

  test('accepts an earlier successful read when a newer read fails', async () => {
    vi.useFakeTimers()
    let finishEarlier!: (response: Response) => void
    setGeneratedFetch(
      vi
        .fn<typeof fetch>()
        .mockImplementationOnce(
          () =>
            new Promise((resolve) => {
              finishEarlier = resolve
            }),
        )
        .mockRejectedValue(new Error('disconnected')),
    )
    renderSettings()
    await settle()
    window.dispatchEvent(new Event('focus'))
    await settle()
    finishEarlier(Response.json(status({ provider: 'built_in' })))
    await settle()
    expect(screen.getByText('On', { exact: true })).not.toBeNull()
  })

  test('continues polling after a stalled status read times out', async () => {
    vi.useFakeTimers()
    vi.spyOn(AbortSignal, 'timeout').mockImplementation((ms) => {
      const controller = new AbortController()
      setTimeout(() => controller.abort(), ms)
      return controller.signal
    })
    const waiting = status({
      can_change: false,
      job: { state: 'downloading', downloaded: 1, total: 2 },
    })
    const read = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(Response.json(waiting))
      .mockImplementationOnce(
        (_url, init) =>
          new Promise((_resolve, reject) => {
            init?.signal?.addEventListener('abort', () =>
              reject(new DOMException('Aborted', 'AbortError')),
            )
          }),
      )
      .mockResolvedValue(Response.json(status({ provider: 'built_in', can_change: false })))
    setGeneratedFetch(read)
    renderSettings()
    await settle()
    await vi.advanceTimersByTimeAsync(14_000)
    expect(screen.getByText('On', { exact: true })).not.toBeNull()
  })

  test('does not show stale setup details after a retry request fails', async () => {
    vi.useFakeTimers()
    const failed = status({
      job: { state: 'failed', downloaded: 0, total: 0, error: 'Previous failure details' },
    })
    setGeneratedFetch(vi.fn(async () => Response.json(failed)))
    renderSettings({ postFetch: vi.fn(async () => new Response(null, { status: 503 })) })
    await settle()
    await fireEvent.click(screen.getByRole('button', { name: 'Turn on' }))
    await settle()
    expect(screen.getByRole('alert').textContent).toContain(
      "Couldn't turn on search by meaning. Try again.",
    )
    expect(screen.queryByText('Details')).toBeNull()
  })

  test.each([
    ['a viewer who cannot administer the daemon', false, true],
    ['a daemon that cannot change its setup', true, false],
  ])('shows status with no button for %s', async (_name, canAdministerDaemon, canChange) => {
    vi.useFakeTimers()
    setGeneratedFetch(vi.fn(async () => Response.json(status({ can_change: canChange }))))
    renderSettings({ canAdministerDaemon })
    await settle()
    expect(screen.getByText('Off', { exact: true })).not.toBeNull()
    expect(screen.queryByRole('button', { name: 'Turn on' })).toBeNull()
  })

  test('renders count-free indexing without progress counts', async () => {
    vi.useFakeTimers()
    setGeneratedFetch(
      vi.fn(async () =>
        Response.json(
          status({
            can_change: false,
            provider: 'built_in',
            download_bytes: 0,
            indexing: { done: 0, total: 0, failed: false },
          }),
        ),
      ),
    )
    renderSettings({ canAdministerDaemon: false })
    await settle()
    expect(screen.getByText('Turning on', { exact: true })).not.toBeNull()
    expect(screen.queryByText(/Indexing 0 of 0/)).toBeNull()
    expect(screen.queryByRole('progressbar')).toBeNull()
  })

  test.each([
    { indexing: { done: 0, total: 1, failed: true }, cause: undefined },
    {
      indexing: { done: 1, total: 3, failed: true, cause: 'The embedding provider timed out.' },
      cause: 'The embedding provider timed out.',
    },
  ])('shows failed preparation details for $indexing', async ({ indexing, cause }) => {
    vi.useFakeTimers()
    setGeneratedFetch(
      vi.fn(async () =>
        Response.json(
          status({ can_change: false, provider: 'built_in', download_bytes: 0, indexing }),
        ),
      ),
    )
    renderSettings()
    await settle()
    expect(screen.queryByRole('alert')).toBeNull()
    const warning = screen
      .getByText("Couldn't prepare some tasks. Kata keeps trying.")
      .closest('[role="status"]')
    expect((warning as HTMLElement | null)?.dataset.tone).toBe('warning')
    if (!cause) {
      expect(screen.queryByText('Details')).toBeNull()
    } else {
      const details = screen.getByText('Details').closest('details')
      expect(details?.open).toBe(false)
      await fireEvent.click(screen.getByText('Details'))
      expect(details?.open).toBe(true)
      expect(screen.getByText(cause)).not.toBeNull()
    }
  })

  test('asks a viewer to contact an administrator when setup fails', async () => {
    vi.useFakeTimers()
    const error =
      'Search by meaning could not be turned on. Ask a daemon administrator for details.'
    setGeneratedFetch(
      vi.fn(async () =>
        Response.json(
          status({ can_change: false, job: { state: 'failed', downloaded: 0, total: 0, error } }),
        ),
      ),
    )
    renderSettings({ canAdministerDaemon: false })
    await settle()
    expect(screen.getByRole('alert').textContent).toContain(error)
    expect(screen.queryByText('Details')).toBeNull()
  })

  test.each([undefined, 'daemon.example'])(
    'keeps shared download wording and retry after failure for host=%s',
    async (remoteHost) => {
      vi.useFakeTimers()
      setGeneratedFetch(
        vi.fn(async () =>
          Response.json(
            status({
              job: {
                state: 'failed',
                downloaded: 0,
                total: 0,
                error:
                  "Couldn't prepare the database for search. Check database access and pgvector.",
              },
            }),
          ),
        ),
      )
      render(SearchSettings, {
        props: { canAdministerDaemon: true, writable: true, postFetch: fetch, remoteHost },
      })
      await settle()
      expect(
        screen.getByText(
          remoteHost
            ? `Downloads 290 MB once to ${remoteHost}`
            : 'Downloads 290 MB once, shared by all Kenn apps',
        ),
      ).not.toBeNull()
      const details = screen.getByText('Details').closest('details')
      expect(details?.open).toBe(false)
      await fireEvent.click(screen.getByText('Details'))
      expect(details?.open).toBe(true)
      expect(
        screen.getByText(
          "Couldn't prepare the database for search. Check database access and pgvector.",
        ),
      ).not.toBeNull()
      expect(screen.getByRole('button', { name: 'Turn on' }).hasAttribute('disabled')).toBe(false)
    },
  )

  test('shows Ollama as on without a switch or download action', async () => {
    vi.useFakeTimers()
    setGeneratedFetch(
      vi.fn(async () =>
        Response.json(status({ provider: 'ollama', can_change: false, download_bytes: 0 })),
      ),
    )
    renderSettings()
    await settle()
    expect(screen.getByText('On · Ollama', { exact: true })).not.toBeNull()
    expect(screen.queryByText('Switching keeps your index')).toBeNull()
    expect(screen.queryByText(/Downloads 290 MB/)).toBeNull()
  })

  test('shows the server details during indexing', async () => {
    vi.useFakeTimers()
    setGeneratedFetch(
      vi.fn(async () =>
        Response.json(
          status({
            provider: 'other',
            endpoint: 'http://127.0.0.1:4600/v1',
            model: 'shared-model',
            dimensions: 768,
            can_change: false,
            download_bytes: 0,
            indexing: { done: 1, total: 3, failed: false },
          }),
        ),
      ),
    )
    renderSettings()
    await settle()
    expect(
      screen.getByText('http://127.0.0.1:4600/v1 · shared-model · 768 dimensions', { exact: true }),
    ).not.toBeNull()
  })

  test('sends one unproxied request per click and shows the download it starts', async () => {
    vi.useFakeTimers()
    const read = vi.fn<typeof fetch>(async () => Response.json(status()))
    setGeneratedFetch(read)
    let accept!: () => void
    const turnOn = vi.fn<typeof fetch>(
      () =>
        new Promise<Response>((resolve) => {
          accept = () =>
            resolve(
              Response.json(
                status({ job: { state: 'downloading', downloaded: 0, total: 290_000_000 } }),
                { status: 202 },
              ),
            )
        }),
    )
    vi.stubGlobal('fetch', turnOn)
    renderSettings()
    await settle()
    const button = screen.getByRole('button', { name: 'Turn on' })
    await fireEvent.click(button)
    await fireEvent.click(button)
    accept()
    await settle()
    expect(turnOn).toHaveBeenCalledTimes(1)
    const request = turnOn.mock.calls[0]!
    expect(new URL(requestURL(request[0])).pathname).toBe('/api/v1/embeddings/local')
    expect(request[1]?.method).toBe('POST')
    expect(read.mock.calls.every(([, init]) => (init?.method ?? 'GET') === 'GET')).toBe(true)
    expect(
      screen.getByText('Downloading 0 MB of 290 MB · Keyword search works meanwhile'),
    ).not.toBeNull()
  })

  test('ignores the failed-request refresh if a later Turn on starts first', async () => {
    vi.useFakeTimers()
    let late!: (response: Response) => void
    const read = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(Response.json(status()))
      .mockImplementationOnce(
        () =>
          new Promise<Response>((resolve) => {
            late = resolve
          }),
      )
      .mockResolvedValue(Response.json(status({ provider: 'built_in', can_change: false })))
    setGeneratedFetch(read)
    const postFetch = vi
      .fn<typeof fetch>()
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
      .mockResolvedValueOnce(
        Response.json(
          status({
            can_change: false,
            job: { state: 'downloading', downloaded: 0, total: 290_000_000 },
          }),
          { status: 202 },
        ),
      )
    renderSettings({ postFetch })
    await settle()
    await fireEvent.click(screen.getByRole('button', { name: 'Turn on' }))
    await settle()
    expect(read).toHaveBeenCalledTimes(2)
    await fireEvent.click(screen.getByRole('button', { name: 'Turn on' }))
    await settle()
    late(Response.json(status()))
    await settle()
    expect(screen.getByText(/^Downloading /)).not.toBeNull()
  })

  describe('Turn off', () => {
    const on = (patch: Partial<LocalEmbeddingsStatus> = {}) =>
      status({
        provider: 'built_in',
        download_bytes: 0,
        can_change: false,
        can_turn_off: true,
        ...patch,
      })

    const withoutTurnOff = () => {
      const current: Partial<LocalEmbeddingsStatus> = on()
      delete current.can_turn_off
      return current as LocalEmbeddingsStatus
    }

    test('shows Turn off for a direct spoke without a local provider', async () => {
      vi.useFakeTimers()
      setGeneratedFetch(vi.fn(async () => Response.json(on({ provider: 'none' }))))
      renderSettings()
      await settle()
      expect(screen.getByRole('button', { name: 'Turn off' })).not.toBeNull()
      expect(screen.queryByRole('button', { name: 'Turn on' })).toBeNull()
    })

    test.each([
      ['a viewer who cannot administer the daemon', false, on()],
      ['a daemon that does not report can_turn_off', true, withoutTurnOff()],
    ])('shows status with no button for %s', async (_name, canAdministerDaemon, current) => {
      vi.useFakeTimers()
      setGeneratedFetch(vi.fn(async () => Response.json(current)))
      renderSettings({ canAdministerDaemon })
      await settle()
      expect(screen.queryByRole('button', { name: 'Turn off' })).toBeNull()
    })

    test('sends one unproxied DELETE and shows Off with Turn on', async () => {
      vi.useFakeTimers()
      setGeneratedFetch(vi.fn<typeof fetch>(async () => Response.json(on())))
      let accept!: () => void
      const turnOff = vi.fn<typeof fetch>(
        () =>
          new Promise<Response>((resolve) => {
            accept = () => resolve(Response.json(status(), { status: 202 }))
          }),
      )
      vi.stubGlobal('fetch', turnOff)
      renderSettings()
      await settle()
      const button = screen.getByRole('button', { name: 'Turn off' })
      await fireEvent.click(button)
      expect(button.matches(':disabled')).toBe(true)
      accept()
      await settle()
      expect(turnOff).toHaveBeenCalledTimes(1)
      const request = turnOff.mock.calls[0]!
      expect(new URL(requestURL(request[0])).pathname).toBe('/api/v1/embeddings/local')
      expect(request[1]?.method).toBe('DELETE')
      expect(screen.getByText('Off', { exact: true })).not.toBeNull()
      expect(screen.getByRole('button', { name: 'Turn on' })).not.toBeNull()
      expect(screen.queryByRole('button', { name: 'Turn off' })).toBeNull()
      expect(screen.queryByText(/restart/i)).toBeNull()
    })

    test('shows an error with the button to retry when the request is refused', async () => {
      vi.useFakeTimers()
      setGeneratedFetch(vi.fn(async () => Response.json(on())))
      renderSettings({ postFetch: vi.fn(async () => new Response(null, { status: 409 })) })
      await settle()
      await fireEvent.click(screen.getByRole('button', { name: 'Turn off' }))
      await settle()
      expect(screen.getByRole('alert').textContent).toContain(
        "Couldn't turn off search by meaning. Try again.",
      )
      expect(screen.getByRole('button', { name: 'Turn off' })).not.toBeNull()
    })
  })

  test('stops polling while Off', async () => {
    vi.useFakeTimers()
    const read = vi.fn<typeof fetch>(async () => Response.json(status()))
    setGeneratedFetch(read)
    renderSettings()
    await settle()
    await vi.advanceTimersByTimeAsync(10000)
    expect(read).toHaveBeenCalledOnce()
  })

  test('aborts reads and stops polling when navigation removes Settings', async () => {
    vi.useFakeTimers()
    const read = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(
        Response.json(
          status({
            can_change: false,
            job: { state: 'downloading', downloaded: 0, total: 290_000_000 },
          }),
        ),
      )
      .mockImplementation(() => new Promise<Response>(() => {}))
    setGeneratedFetch(read)
    const view = renderSettings()
    await settle()
    await vi.advanceTimersByTimeAsync(2000)
    view.unmount()
    expect(read.mock.calls[1]?.[1]?.signal?.aborted).toBe(true)
    await vi.advanceTimersByTimeAsync(10000)
    expect(read).toHaveBeenCalledTimes(2)
  })
})
