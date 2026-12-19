import { describe, expect, it, vi } from 'vitest'

import { parseRoute } from '../router'
import {
  cacheableListSlot,
  createUISnapshotRequest,
  projectUISnapshot,
  reuseOpenSnapshotIntent,
  selectsInSameList,
  SnapshotController,
  snapshotIntentForRoute,
  snapshotRequestIntent,
  uiSnapshotIntentKey,
  type SnapshotRequest,
  type SnapshotResponse,
  type UISnapshot,
  type UISnapshotIntent,
} from './snapshot'

interface TestIntent {
  key: string
}

interface TestSnapshot {
  cursor: number
  capabilities: { writable: boolean; updates: 'sse' | 'poll'; expires_at?: string }
  value: string
}

describe('SnapshotController', () => {
  it('does not cancel a fresh request when an inactive cached list expires', async () => {
    vi.useFakeTimers()
    try {
      const expiry = new Date(Date.now() + 1000).toISOString()
      const pending: Array<ReturnType<typeof deferredSnapshot>> = []
      const request: SnapshotRequest<TestIntent, TestSnapshot> = () => {
        const deferred = deferredSnapshot()
        pending.push(deferred)
        return deferred.promise
      }
      const controller = new SnapshotController(
        request,
        (intent) => intent.key,
        undefined,
        (intent) => intent.key,
      )
      const first = controller.load({ key: 'open' })
      pending[0]!.resolve({
        status: 200,
        etag: 'open',
        snapshot: {
          ...snapshot('open', 1),
          capabilities: { writable: true, updates: 'poll', expires_at: expiry },
        },
      })
      await first
      const second = controller.load({ key: 'logbook' })
      pending[1]!.resolve({ status: 200, etag: 'logbook', snapshot: snapshot('logbook', 2) })
      await second
      const fresh = controller.load({ key: 'other' })
      vi.advanceTimersByTime(1000)
      pending[2]!.resolve({ status: 200, etag: 'other', snapshot: snapshot('other', 3) })
      expect(await fresh).toBe(true)
      expect(controller.state.snapshot?.value).toBe('other')
    } finally {
      vi.useRealTimers()
    }
  })
  it('fences a pending cached restore on roster replacement while keeping the shown list', async () => {
    const pending: Array<ReturnType<typeof deferredSnapshot>> = []
    const request: SnapshotRequest<TestIntent, TestSnapshot> = () => {
      const deferred = deferredSnapshot()
      pending.push(deferred)
      return deferred.promise
    }
    const controller = new SnapshotController(
      request,
      (intent) => intent.key,
      undefined,
      (intent) => intent.key,
    )
    const open = controller.load({ key: 'open' })
    pending[0]!.resolve({ status: 200, etag: 'open', snapshot: snapshot('open', 1) })
    await open
    const logbook = controller.load({ key: 'logbook' })
    pending[1]!.resolve({ status: 200, etag: 'logbook', snapshot: snapshot('logbook', 2) })
    await logbook
    const returning = controller.load({ key: 'open' })
    controller.invalidateCache(true)
    pending[2]!.resolve({ status: 304 })
    expect(await returning).toBe(false)
    expect(controller.state.snapshot?.value).toBe('logbook')
    expect(controller.state.canMutate).toBe(false)
    expect(controller.state.stale).toBe(true)
    const reload = controller.load({ key: 'open' })
    pending[3]!.resolve({ status: 200, etag: 'new', snapshot: snapshot('new', 3) })
    expect(await reload).toBe(true)
  })
  it('revalidates an inactive list before restoring it', async () => {
    const pending: Array<ReturnType<typeof deferredSnapshot>> = []
    const optionsSeen: Array<{ etag?: string }> = []
    const request: SnapshotRequest<TestIntent, TestSnapshot> = (_intent, options) => {
      optionsSeen.push(options)
      const deferred = deferredSnapshot()
      pending.push(deferred)
      return deferred.promise
    }
    const controller = new SnapshotController(
      request,
      (intent) => intent.key,
      undefined,
      (intent) => intent.key,
    )
    const first = controller.load({ key: 'open' })
    pending[0]!.resolve({ status: 200, etag: '"open"', snapshot: snapshot('open', 1) })
    await first
    const second = controller.load({ key: 'logbook' })
    pending[1]!.resolve({ status: 200, etag: '"logbook"', snapshot: snapshot('logbook', 2) })
    await second
    const returning = controller.load({ key: 'open' })
    expect(optionsSeen[2]?.etag).toBe('"open"')
    expect(controller.state.snapshot?.value).toBe('logbook')
    expect(controller.state.loading).toBe(true)
    pending[2]!.resolve({ status: 304 })
    expect(await returning).toBe(true)
    expect(controller.state.snapshot?.value).toBe('open')
    expect(controller.state.cursor).toBe(1)
  })

  it('restores read-only authority and replaces its validator on 304', async () => {
    const request = vi
      .fn<SnapshotRequest<TestIntent, TestSnapshot>>()
      .mockResolvedValueOnce({
        status: 200,
        etag: 'old',
        snapshot: { ...snapshot('open', 1), capabilities: { writable: false, updates: 'poll' } },
      })
      .mockResolvedValueOnce({ status: 200, etag: 'other', snapshot: snapshot('other', 2) })
      .mockResolvedValueOnce({ status: 304, etag: 'new' })
      .mockResolvedValueOnce({ status: 200, etag: 'other', snapshot: snapshot('other', 2) })
      .mockResolvedValueOnce({ status: 304 })
    const controller = new SnapshotController(
      request,
      (intent) => intent.key,
      undefined,
      (intent) => intent.key,
    )
    await controller.load({ key: 'open' })
    await controller.load({ key: 'other' })
    await controller.load({ key: 'open' })
    expect(controller.state.canMutate).toBe(false)
    await controller.load({ key: 'other' })
    await controller.load({ key: 'open' })
    expect(request.mock.calls[4]?.[1].etag).toBe('new')
  })

  it('forgets cached lists after denied navigation', async () => {
    const request = vi
      .fn<SnapshotRequest<TestIntent, TestSnapshot>>()
      .mockResolvedValueOnce({ status: 200, etag: 'open', snapshot: snapshot('open', 1) })
      .mockRejectedValueOnce(new Error('denied'))
      .mockResolvedValueOnce({ status: 200, etag: 'fresh', snapshot: snapshot('fresh', 2) })
    const controller = new SnapshotController(
      request,
      (intent) => intent.key,
      undefined,
      (intent) => intent.key,
    )
    await controller.load({ key: 'open' })
    await controller.load({ key: 'other' })
    await controller.load({ key: 'open' })
    expect(request.mock.calls[2]?.[1].etag).toBeUndefined()
  })

  it('does not reuse a list after its authority expires', async () => {
    const expiry = new Date(Date.now() + 60_000).toISOString()
    const request = vi
      .fn<SnapshotRequest<TestIntent, TestSnapshot>>()
      .mockResolvedValueOnce({
        status: 200,
        etag: 'open',
        snapshot: {
          ...snapshot('open', 1),
          capabilities: { writable: false, updates: 'poll', expires_at: expiry },
        },
      })
      .mockResolvedValueOnce({ status: 200, etag: 'other', snapshot: snapshot('other', 2) })
      .mockResolvedValueOnce({ status: 200, etag: 'fresh', snapshot: snapshot('fresh', 3) })
    const controller = new SnapshotController(
      request,
      (intent) => intent.key,
      undefined,
      (intent) => intent.key,
    )
    await controller.load({ key: 'open' })
    await controller.load({ key: 'other' })
    vi.useFakeTimers()
    try {
      vi.setSystemTime(new Date(Date.parse(expiry) + 1))
      await controller.load({ key: 'open' })
      expect(request.mock.calls[2]?.[1].etag).toBeUndefined()
    } finally {
      vi.useRealTimers()
    }
  })

  it('withdraws an active snapshot when its authority expires', async () => {
    vi.useFakeTimers()
    try {
      const expiry = new Date(Date.now() + 1000).toISOString()
      const controller = new SnapshotController<TestIntent, TestSnapshot>(
        async () => ({
          status: 200,
          etag: 'open',
          snapshot: {
            ...snapshot('open', 1),
            capabilities: { writable: true, updates: 'poll', expires_at: expiry },
          },
        }),
        (intent) => intent.key,
        undefined,
        (intent) => intent.key,
      )
      await controller.load({ key: 'open' })
      vi.advanceTimersByTime(1000)
      expect(controller.state.snapshot).toBeUndefined()
      expect(controller.state.canMutate).toBe(false)
      expect(controller.state.error).toBe('Workspace access expired')
    } finally {
      vi.useRealTimers()
    }
  })

  it('never accepts a snapshot that arrives after its authority expires', async () => {
    const controller = new SnapshotController<TestIntent, TestSnapshot>(
      async () => ({
        status: 200,
        etag: 'expired',
        snapshot: {
          ...snapshot('expired', 1),
          capabilities: { writable: true, updates: 'poll', expires_at: '2000-01-01T00:00:00Z' },
        },
      }),
      (intent) => intent.key,
    )
    expect(await controller.load({ key: 'open' })).toBe(false)
    expect(controller.state.snapshot).toBeUndefined()
  })

  it('does not reuse a validator for a different request in the same slot', async () => {
    const request = vi
      .fn<SnapshotRequest<TestIntent, TestSnapshot>>()
      .mockResolvedValue({ status: 200, etag: 'etag', snapshot: snapshot('list', 1) })
    const controller = new SnapshotController(
      request,
      (intent) => intent.key,
      undefined,
      () => 'list',
    )
    await controller.load({ key: 'daemon-a-filter-a' })
    await controller.load({ key: 'daemon-b-filter-a' })
    expect(request.mock.calls[1]?.[1].etag).toBeUndefined()
  })

  it('keeps a full reload required when an older response arrives', async () => {
    const pending: Array<ReturnType<typeof deferredSnapshot>> = []
    const options: Array<{ full: boolean; etag?: string }> = []
    const request: SnapshotRequest<TestIntent, TestSnapshot> = (_intent, opts) => {
      options.push(opts)
      const deferred = deferredSnapshot()
      pending.push(deferred)
      return deferred.promise
    }
    const controller = new SnapshotController(
      request,
      (intent) => intent.key,
      undefined,
      (intent) => intent.key,
    )
    const first = controller.load({ key: 'open' })
    pending[0]!.resolve({ status: 200, etag: 'open', snapshot: snapshot('open', 1) })
    await first
    const old = controller.load({ key: 'open' })
    const reset = controller.load({ key: 'other' }, { full: true })
    pending[1]!.resolve({ status: 304 })
    await old
    const replacement = controller.load({ key: 'open' })
    expect(options[3]?.full).toBe(true)
    expect(options[3]?.etag).toBeUndefined()
    pending[2]!.resolve({ status: 200, etag: 'old', snapshot: snapshot('old', 2) })
    await reset
    pending[3]!.resolve({ status: 200, etag: 'new', snapshot: snapshot('new', 3) })
    await replacement
    expect(controller.state.snapshot?.value).toBe('new')
  })

  it('drops an old validator when a fresh response has no ETag', async () => {
    const request = vi
      .fn<SnapshotRequest<TestIntent, TestSnapshot>>()
      .mockResolvedValueOnce({ status: 200, etag: 'old', snapshot: snapshot('open', 1) })
      .mockResolvedValueOnce({ status: 200, etag: '', snapshot: snapshot('open', 2) })
      .mockResolvedValueOnce({ status: 200, etag: 'other', snapshot: snapshot('other', 3) })
      .mockResolvedValueOnce({ status: 200, etag: 'new', snapshot: snapshot('open', 4) })
    const controller = new SnapshotController(
      request,
      (intent) => intent.key,
      undefined,
      (intent) => intent.key,
    )
    await controller.load({ key: 'open' })
    await controller.load({ key: 'open' })
    await controller.load({ key: 'other' })
    await controller.load({ key: 'open' })
    expect(request.mock.calls[3]?.[1].etag).toBeUndefined()
  })
  it('aborts the previous generation and rejects a slow old route', async () => {
    const pending: Array<ReturnType<typeof deferredSnapshot>> = []
    const request: SnapshotRequest<TestIntent, TestSnapshot> = (intent, options) => {
      const deferred = deferredSnapshot()
      deferred.intent = intent
      deferred.signal = options.signal
      pending.push(deferred)
      return deferred.promise
    }
    const controller = new SnapshotController(request, (intent) => intent.key)

    const oldLoad = controller.load({ key: 'old-route' })
    const newLoad = controller.load({ key: 'new-route' })
    expect(pending[0]?.signal?.aborted).toBe(true)
    pending[1]?.resolve({
      status: 200,
      etag: '"new"',
      snapshot: snapshot('new-route', 2),
    })
    await newLoad
    pending[0]?.resolve({
      status: 200,
      etag: '"old"',
      snapshot: snapshot('old-route', 1),
    })
    await oldLoad

    expect(controller.state.intent).toEqual({ key: 'new-route' })
    expect(controller.state.snapshot?.value).toBe('new-route')
    expect(controller.state.cursor).toBe(2)
  })

  it('settles only after every load that replaced the one in flight', async () => {
    const pending: Array<ReturnType<typeof deferredSnapshot>> = []
    const request: SnapshotRequest<TestIntent, TestSnapshot> = () => {
      const deferred = deferredSnapshot()
      pending.push(deferred)
      return deferred.promise
    }
    const controller = new SnapshotController(request, (intent) => intent.key)
    const accept = (index: number) =>
      pending[index]!.resolve({ status: 200, etag: '"ok"', snapshot: snapshot('new', index) })
    void controller.load({ key: 'same-route' })
    let settled = false
    const waiting = controller.settled().then(() => {
      settled = true
    })

    void controller.load({ key: 'same-route' })
    accept(0)
    await new Promise((resolve) => setTimeout(resolve, 0))
    void controller.load({ key: 'same-route' })
    accept(1)
    await new Promise((resolve) => setTimeout(resolve, 0))
    expect(settled).toBe(false)
    accept(2)
    await waiting

    expect(controller.state.canMutate).toBe(true)
  })

  it('retains accepted authority on 304 and hands its cursor to subscribers', async () => {
    const requests: Array<{ etag?: string }> = []
    const accepted: number[] = []
    const request: SnapshotRequest<TestIntent, TestSnapshot> = async (_intent, options) => {
      requests.push(options.etag ? { etag: options.etag } : {})
      if (requests.length === 1) {
        return { status: 200, etag: '"first"', snapshot: snapshot('first', 17) }
      }
      return { status: 304, etag: '"first"' }
    }
    const controller = new SnapshotController(request, (intent) => intent.key)
    controller.subscribe((state) => {
      if (state.snapshot && !state.loading) accepted.push(state.cursor)
    })

    await controller.load({ key: 'same-route' })
    const first = controller.state.snapshot
    await controller.load({ key: 'same-route' })

    expect(requests[1]?.etag).toBe('"first"')
    expect(controller.state.snapshot).toBe(first)
    expect(controller.state.stale).toBe(false)
    expect(accepted.at(-1)).toBe(17)
  })

  it('requests retries only before the first snapshot is accepted', async () => {
    const request = vi
      .fn<SnapshotRequest<TestIntent, TestSnapshot>>()
      .mockResolvedValue({ status: 200, etag: '"ok"', snapshot: snapshot('safe', 4) })
    const controller = new SnapshotController(request, (intent) => intent.key)
    await controller.load({ key: 'same-route' })
    await controller.load({ key: 'same-route' })
    expect(request.mock.calls.map(([, options]) => options.retry)).toEqual([true, false])
  })

  it('retains but stale-marks authority after a safe generic failure', async () => {
    const request = vi
      .fn<SnapshotRequest<TestIntent, TestSnapshot>>()
      .mockResolvedValueOnce({ status: 200, etag: '"ok"', snapshot: snapshot('safe', 4) })
      .mockRejectedValueOnce(new Error('request carried a credential-shaped value'))
    const controller = new SnapshotController(request, (intent) => intent.key)

    expect(await controller.load({ key: 'same-route' })).toBe(true)
    expect(await controller.load({ key: 'same-route' })).toBe(false)

    expect(controller.state.snapshot?.value).toBe('safe')
    expect(controller.state.stale).toBe(true)
    expect(controller.state.canMutate).toBe(false)
    expect(controller.state.error).toBe("Couldn't load workspace")
  })

  it('distinguishes expired browser authority from a transient snapshot failure', async () => {
    const fetcher = vi.fn(async () => new Response('', { status: 401 }))
    const request: SnapshotRequest<TestIntent, TestSnapshot> = async (_intent, options) => {
      const response = await fetcher()
      if (options.signal.aborted) throw new DOMException('Aborted', 'AbortError')
      if (!response.ok) {
        const error = new Error('Snapshot unavailable')
        error.name = response.status === 401 ? 'AuthenticationRequiredError' : 'Error'
        throw error
      }
      throw new Error('unexpected response')
    }
    const controller = new SnapshotController(request, (intent) => intent.key)

    await controller.load({ key: 'same-route' })

    expect(controller.state).toMatchObject({
      loading: false,
      stale: false,
      canMutate: false,
      authenticationRequired: true,
    })
  })

  it('revalidates the accepted intent without withdrawing write authority', async () => {
    const pending: Array<ReturnType<typeof deferredSnapshot>> = []
    const request: SnapshotRequest<TestIntent, TestSnapshot> = () => {
      const deferred = deferredSnapshot()
      pending.push(deferred)
      return deferred.promise
    }
    const controller = new SnapshotController(request, (intent) => intent.key)
    const first = controller.load({ key: 'same-route' })
    pending[0]?.resolve({ status: 200, etag: '"first"', snapshot: snapshot('first', 3) })
    await first

    const revalidation = controller.load({ key: 'same-route' })

    expect(controller.state).toMatchObject({ loading: false, canMutate: true })
    pending[1]?.resolve({ status: 200, etag: '"second"', snapshot: snapshot('second', 4) })
    await revalidation
    expect(controller.state.snapshot?.value).toBe('second')
    expect(controller.state.canMutate).toBe(true)
  })

  it('withdraws write authority while a full reload or another intent loads', async () => {
    const pending: Array<ReturnType<typeof deferredSnapshot>> = []
    const request: SnapshotRequest<TestIntent, TestSnapshot> = () => {
      const deferred = deferredSnapshot()
      pending.push(deferred)
      return deferred.promise
    }
    const controller = new SnapshotController(request, (intent) => intent.key)
    const first = controller.load({ key: 'same-route' })
    pending[0]?.resolve({ status: 200, etag: '"first"', snapshot: snapshot('first', 3) })
    await first

    void controller.load({ key: 'same-route' }, { full: true })
    expect(controller.state).toMatchObject({ loading: true, canMutate: false })
    void controller.load({ key: 'other-route' })
    expect(controller.state).toMatchObject({ loading: true, canMutate: false })
  })

  it('keeps write authority while a selection in the shown list loads', async () => {
    const pending: Array<ReturnType<typeof deferredSnapshot>> = []
    const request: SnapshotRequest<UISnapshotIntent, TestSnapshot> = () => {
      const deferred = deferredSnapshot()
      pending.push(deferred)
      return deferred.promise
    }
    const controller = new SnapshotController(request, uiSnapshotIntentKey, selectsInSameList)
    const list = (selectedIssueUID?: string, includeGraph = false): UISnapshotIntent => ({
      view: 'all-open',
      statuses: [],
      owners: [],
      labels: [],
      relationships: [],
      ...(selectedIssueUID === undefined ? {} : { selectedIssueUID }),
      includeGraph,
      includeHistory: selectedIssueUID !== undefined,
    })
    const first = controller.load(list())
    pending[0]?.resolve({ status: 200, etag: '"first"', snapshot: snapshot('first', 3) })
    await first

    void controller.load(list('01J00000000000000000000001'))
    expect(controller.state).toMatchObject({ loading: true, canMutate: true })

    void controller.load(list('01J00000000000000000000001', true))
    expect(controller.state).toMatchObject({ loading: true, canMutate: false })
    void controller.load({ ...list('01J00000000000000000000001'), view: 'closed' })
    expect(controller.state).toMatchObject({ loading: true, canMutate: false })
  })

  it('clears accepted authority before changing daemon ownership', async () => {
    const controller = new SnapshotController<TestIntent, TestSnapshot>(
      async () => ({ status: 200, etag: '"first"', snapshot: snapshot('first', 9) }),
      (intent) => intent.key,
    )
    await controller.load({ key: 'example-local' })

    controller.clear()

    expect(controller.state).toMatchObject({
      intent: undefined,
      snapshot: undefined,
      etag: undefined,
      cursor: 0,
      loading: false,
      canMutate: false,
    })
  })
})

describe('snapshotIntentForRoute', () => {
  it('caches only unselected open lists and the first Logbook page', () => {
    const base: UISnapshotIntent = {
      view: 'all-open',
      statuses: [],
      owners: [],
      labels: [],
      relationships: [],
      includeGraph: false,
      includeHistory: false,
    }
    expect(cacheableListSlot(base)).toBe('all-open')
    expect(cacheableListSlot({ ...base, selectedIssueUID: 'issue' })).toBeUndefined()
    expect(cacheableListSlot({ ...base, closedLimit: 100 })).toBeUndefined()
    expect(cacheableListSlot({ ...base, view: 'logbook', closedLimit: 100 })).toBe('logbook')
    expect(cacheableListSlot({ ...base, view: 'logbook', closedLimit: 200 })).toBeUndefined()
    expect(cacheableListSlot({ ...base, view: 'logbook' })).toBeUndefined()
  })
  it('loads open and closed issues for the board so Done has cards', () => {
    const route = parseRoute(new URL('https://daemon.example/kata?layout=board'))
    if (route.kind === 'route-error') throw new Error('expected a Kata route')

    const intent = snapshotIntentForRoute(route, new Date('2026-09-01T00:30:00Z'), 'UTC')

    expect(intent.view).toBe('all-open')
    expect(intent.statuses).toEqual(['all'])
  })

  it('shows the whole scope on the board whatever system view the URL names', () => {
    const route = parseRoute(new URL('https://daemon.example/kata?view=today&layout=board'))
    if (route.kind === 'route-error') throw new Error('expected a Kata route')

    const intent = snapshotIntentForRoute(route, new Date('2026-09-01T00:30:00Z'), 'UTC')

    expect(intent.view).toBe('all-open')
    expect(intent.localDate).toBeUndefined()
  })

  it('asks the board for one page of closed issues', () => {
    const route = parseRoute(new URL('https://daemon.example/kata?layout=board'))
    if (route.kind === 'route-error') throw new Error('expected a Kata route')

    expect(snapshotIntentForRoute(route).closedLimit).toBe(30)
    expect(
      snapshotIntentForRoute(route, undefined, undefined, { closedLimit: 90 }).closedLimit,
    ).toBe(90)
  })

  it('pages the Logbook independently and keeps all history reachable', () => {
    const route = parseRoute(new URL('https://daemon.example/kata?view=logbook'))
    if (route.kind === 'route-error') throw new Error('expected a Kata route')

    expect(snapshotIntentForRoute(route).closedLimit).toBe(100)
    expect(
      snapshotIntentForRoute(route, undefined, undefined, { logbookLimit: 200 }).closedLimit,
    ).toBe(200)
    expect(
      snapshotIntentForRoute(route, undefined, undefined, { logbookLimit: 'all' }),
    ).not.toHaveProperty('closedLimit')
  })

  it('keeps an explicit status filter on the board', () => {
    const route = parseRoute(new URL('https://daemon.example/kata?layout=board&status=open'))
    if (route.kind === 'route-error') throw new Error('expected a Kata route')

    expect(snapshotIntentForRoute(route).statuses).toEqual(['open'])
  })

  it('includes the browser timezone for non-calendar collections', () => {
    const route = parseRoute(new URL('https://daemon.example/kata?view=all-open'))
    if (route.kind === 'route-error') throw new Error('expected a Kata route')

    const intent = snapshotIntentForRoute(
      route,
      new Date('2026-09-01T00:30:00Z'),
      'America/Los_Angeles',
    )

    expect(intent.timeZone).toBe('America/Los_Angeles')
    expect(intent.localDate).toBeUndefined()
  })

  it('loads Inbox, Scheduled, and the landing route from the all-open collection', () => {
    for (const url of [
      'https://daemon.example/kata',
      'https://daemon.example/kata?view=inbox',
      'https://daemon.example/kata?view=scheduled',
      'https://daemon.example/kata?view=attention',
    ]) {
      const route = parseRoute(new URL(url))
      if (route.kind === 'route-error') throw new Error('expected a Kata route')

      const intent = snapshotIntentForRoute(route, new Date('2026-09-01T00:30:00Z'), 'UTC')

      expect(intent.view, url).toBe('all-open')
      expect(intent.localDate, url).toBeUndefined()
      expect(intent.timeZone, url).toBe('UTC')
    }
  })

  it('keeps Today on the calendar collection with the browser date', () => {
    const route = parseRoute(new URL('https://daemon.example/kata?view=today'))
    if (route.kind === 'route-error') throw new Error('expected a Kata route')

    const intent = snapshotIntentForRoute(
      route,
      new Date('2026-09-01T00:30:00Z'),
      'America/Los_Angeles',
    )

    expect(intent.view).toBe('today')
    expect(intent.localDate).toBe('2026-08-31')
  })

  it.each(['credentials', 'settings'])(
    'maps the %s screen to an unselected ordinary authority snapshot',
    (view) => {
      const route = parseRoute(
        new URL(
          `https://daemon.example/kata?view=${view}&issue=01HZNQ7VFPK1XGD8R5MABCD4EX&owner=private-actor`,
        ),
      )
      if (route.kind === 'route-error') throw new Error('expected credentials route')

      expect(snapshotIntentForRoute(route, new Date('2026-09-15T12:00:00Z'), 'UTC')).toEqual({
        view: 'all-open',
        statuses: [],
        owners: [],
        labels: [],
        relationships: [],
        includeGraph: false,
        includeHistory: false,
        timeZone: 'UTC',
      })
    },
  )
})

describe('snapshotRequestIntent', () => {
  it.each(['delegated', 'today'])('only reuses a compatible default open list for %s', (view) => {
    const request = (query: string) => {
      const route = parseRoute(new URL('https://daemon.example/kata?view=' + query))
      if (route.kind === 'route-error') throw new Error('expected a Kata route')
      return snapshotIntentForRoute(route)
    }
    const open = request('inbox')
    const target = request(view)
    expect(reuseOpenSnapshotIntent(snapshotRequestIntent(target))).toEqual(target)
    expect(reuseOpenSnapshotIntent(snapshotRequestIntent(target), open)).toEqual(open)
    const scoped = snapshotRequestIntent({ ...target, projectUID: '01J00000000000000000000002' })
    expect(reuseOpenSnapshotIntent(scoped, open)).toEqual(open)
    for (const overrides of [
      { statuses: ['open'] },
      { statuses: ['closed'] },
      { statuses: ['all'] },
      { owners: ['user-a'] },
      { labels: ['ready'] },
      { relationships: ['parent'] },
      { text: 'search' },
      { selectedIssueUID: '01J00000000000000000000002', includeHistory: true },
    ]) {
      const filtered = { ...target, ...overrides }
      expect(
        reuseOpenSnapshotIntent(snapshotRequestIntent(filtered), { ...open, ...overrides }),
      ).toEqual(filtered)
    }
    for (const changes of [
      { daemonID: 'other' },
      { timeZone: 'Other/Zone' },
      { statuses: ['closed'] },
      { closedLimit: 30 },
    ]) {
      expect(reuseOpenSnapshotIntent(target, { ...open, ...changes })).toEqual(target)
    }
    const remote = { ...open, daemonID: 'remote' }
    expect(reuseOpenSnapshotIntent({ ...target, daemonID: 'remote' }, remote)).toEqual(remote)
  })

  it('requests every project, since the project list is filtered from it', () => {
    expect(
      snapshotRequestIntent({
        view: 'all-open',
        projectUID: '01J00000000000000000000002',
        statuses: ['open'],
        owners: ['user-a'],
        labels: [],
        relationships: [],
        includeGraph: false,
        includeHistory: false,
        timeZone: 'UTC',
      }),
    ).toEqual({
      view: 'all-open',
      statuses: ['open'],
      owners: ['user-a'],
      labels: [],
      relationships: [],
      includeGraph: false,
      includeHistory: false,
      timeZone: 'UTC',
    })
  })

  it("keeps a paged board's project, so Done pages and counts that project's closed issues", () => {
    const board = {
      view: 'all-open' as const,
      projectUID: '01J00000000000000000000002',
      statuses: ['all'],
      owners: [],
      labels: [],
      relationships: [],
      includeGraph: false,
      includeHistory: false,
      timeZone: 'UTC',
      closedLimit: 30,
    }
    expect(snapshotRequestIntent(board)).toEqual(board)
  })

  it('keeps the project when loading all Logbook history', () => {
    const route = parseRoute(
      new URL('https://daemon.example/kata?view=logbook&scope=01J00000000000000000000002'),
    )
    if (route.kind === 'route-error') throw new Error('expected a Kata route')
    const intent = snapshotIntentForRoute(route, undefined, undefined, { logbookLimit: 'all' })
    expect(snapshotRequestIntent(intent)).toEqual(intent)
  })

  it('keeps the project of a text search, so other projects cannot affect its matches', () => {
    const search = {
      view: 'all-open' as const,
      projectUID: '01J00000000000000000000002',
      statuses: ['open' as const],
      owners: [],
      labels: [],
      relationships: [],
      text: 'deploy',
      includeGraph: false,
      includeHistory: false,
      timeZone: 'UTC',
    }
    expect(snapshotRequestIntent(search)).toEqual(search)
  })
})

describe('projectUISnapshot', () => {
  it('keeps one project and the links that touch it, like the daemon project view', () => {
    const issue = (uid: string, projectUID: string) => ({
      uid,
      project_uid: projectUID,
      title: uid,
    })
    const link = (from: string, to: string) => ({
      from_issue_uid: from,
      to_issue_uid: to,
      type: 'blocks',
    })
    const all = {
      contract_version: '3',
      cursor: 41,
      capabilities: { writable: true, updates: 'sse' },
      origin: 'https://daemon.example',
      origin_stable: true,
      catalog: [{ project: { uid: 'project-a' } }, { project: { uid: 'project-b' } }],
      collection: [
        issue('issue-a1', 'project-a'),
        issue('issue-b1', 'project-b'),
        issue('issue-a2', 'project-a'),
      ],
      collection_links: [
        link('issue-a1', 'issue-b1'),
        link('issue-b1', 'issue-x9'),
        link('issue-x8', 'issue-a2'),
      ],
    } as unknown as UISnapshot

    const projected = projectUISnapshot(all, 'project-a')

    expect(projected.cursor).toBe(41)
    expect(projected.catalog).toBe(all.catalog)
    expect(projected.collection.map(({ uid }) => uid)).toEqual(['issue-a1', 'issue-a2'])
    expect(projected.collection_links).toEqual([
      link('issue-a1', 'issue-b1'),
      link('issue-x8', 'issue-a2'),
    ])
  })
})

describe('createUISnapshotRequest', () => {
  it('delegates snapshot transport and query serialization to the generated client', async () => {
    const generatedRequest = vi.fn(async () => ({
      status: 200 as const,
      headers: new Headers({ ETag: '"snapshot"' }),
      data: {
        contract_version: '3',
        cursor: 9,
        capabilities: { writable: true, updates: 'poll' },
      } as UISnapshot,
    }))
    const request = createUISnapshotRequest(generatedRequest)
    const signal = new AbortController().signal

    const response = await request(
      {
        view: 'all-open',
        statuses: ['open', 'closed'],
        owners: ['agent-a'],
        labels: ['urgent'],
        relationships: ['blocks'],
        includeGraph: true,
        includeHistory: false,
        timeZone: 'America/New_York',
        closedLimit: 60,
      },
      { signal, etag: '"previous"', full: false },
    )

    expect(generatedRequest).toHaveBeenCalledWith(
      {
        view: 'all-open',
        status: ['open', 'closed'],
        owner: ['agent-a'],
        label: ['urgent'],
        relationship: ['blocks'],
        include_graph: true,
        include_history: false,
        time_zone: 'America/New_York',
        closed_limit: 60,
      },
      { signal, headers: { 'If-None-Match': '"previous"' } },
    )
    expect(response).toEqual({
      status: 200,
      etag: '"snapshot"',
      snapshot: expect.objectContaining({ cursor: 9 }) as unknown,
    })
  })

  it.each([
    {
      label: 'unknown scope kind',
      capabilities: {
        writable: true,
        updates: 'poll',
        actor_policy: 'token',
        scope: {
          kind: 'project',
          project_uid: '01HZNQ7VFPK1XGD8R5MABCD4EX',
          root_issue_uid: '01HZNQ7VFPK1XGD8R5MABCD5YZ',
        },
        expires_at: '2099-01-01T00:00:00Z',
        allowed_actions: ['issue.read'],
        close_requires_evidence: true,
      },
    },
    {
      label: 'expired scope',
      capabilities: {
        writable: true,
        updates: 'poll',
        actor_policy: 'token',
        scope: {
          kind: 'issue_subtree',
          project_uid: '01HZNQ7VFPK1XGD8R5MABCD4EX',
          root_issue_uid: '01HZNQ7VFPK1XGD8R5MABCD5YZ',
        },
        expires_at: '2000-01-01T00:00:00Z',
        allowed_actions: ['issue.read'],
        close_requires_evidence: true,
      },
    },
    {
      label: 'partial scope capabilities',
      capabilities: {
        writable: true,
        updates: 'poll',
        actor_policy: 'token',
        scope: {
          kind: 'issue_subtree',
          project_uid: '01HZNQ7VFPK1XGD8R5MABCD4EX',
          root_issue_uid: '01HZNQ7VFPK1XGD8R5MABCD5YZ',
        },
        expires_at: '2099-01-01T00:00:00Z',
      },
    },
  ])('rejects $label before accepting browser authority', async ({ capabilities }) => {
    const generatedRequest = vi.fn(async () => ({
      status: 200 as const,
      headers: new Headers({ ETag: '"snapshot"' }),
      data: {
        contract_version: '3',
        cursor: 9,
        capabilities,
        catalog: [],
        collection: [],
        collection_links: [],
        origin: 'https://daemon.example',
        origin_stable: true,
      } as unknown as UISnapshot,
    }))
    const request = createUISnapshotRequest(generatedRequest)

    await expect(
      request(
        {
          view: 'all-open',
          statuses: [],
          owners: [],
          labels: [],
          relationships: [],
          includeGraph: false,
          includeHistory: false,
        },
        { signal: new AbortController().signal, full: false },
      ),
    ).rejects.toThrow('Invalid issue-scoped authority')
  })
})

function snapshot(value: string, cursor: number): TestSnapshot {
  return { cursor, value, capabilities: { writable: true, updates: 'sse' } }
}

function deferredSnapshot() {
  let resolve!: (value: SnapshotResponse<TestSnapshot>) => void
  const promise = new Promise<SnapshotResponse<TestSnapshot>>((done) => {
    resolve = done
  })
  return {
    promise,
    resolve,
    intent: undefined as TestIntent | undefined,
    signal: undefined as AbortSignal | undefined,
  }
}
