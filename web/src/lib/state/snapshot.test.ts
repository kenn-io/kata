import { describe, expect, it, vi } from 'vitest'

import { newestTopLevel } from '../kata/view'
import { parseRoute } from '../router'
import {
  createUISnapshotRequest,
  keepsEditingEnabled,
  projectUISnapshot,
  reuseOpenSnapshotIntent,
  selectsInSameList,
  SnapshotController,
  snapshotIntentForRoute,
  snapshotRequestIntent,
  uiSnapshotIntentKey,
  withSelectedTask,
  type SnapshotRequest,
  type UISnapshot,
  type UISnapshotIntent,
} from './snapshot'

interface TestIntent {
  key: string
}

interface TestSnapshot {
  cursor: number
  capabilities: { writable: boolean; updates: 'sse' | 'poll' }
  value: string
}

describe('SnapshotController', () => {
  const first = { intent: { key: 'page' }, trim: (page: TestSnapshot) => page }

  it('shows a read-only first page until the full list arrives', async () => {
    const { controller, answer } = patchable()
    const load = controller.load({ key: 'list' }, { first })
    answer(0, 'page', 1)
    await Promise.resolve()
    expect(controller.state).toMatchObject({
      partial: true,
      loading: true,
      canMutate: false,
      etag: undefined,
      cursor: 1,
      snapshot: { value: 'page' },
    })
    answer(1, 'list', 2)
    await load
    expect(controller.state).toMatchObject({
      partial: false,
      loading: false,
      canMutate: true,
      snapshot: { value: 'list' },
    })
  })

  it('waits for the full list without showing an empty preview', async () => {
    const { controller, answer, reads } = patchable()
    const load = controller.load({ key: 'list' }, { first: { ...first, trim: () => null } })
    answer(0, 'empty preview', 1)
    await Promise.resolve()
    expect(controller.state).toMatchObject({ snapshot: undefined, loading: true })
    expect(reads).toHaveLength(2)
    answer(1, 'list', 2)
    expect(await load).toBe(true)
  })

  it('cancels the first page before it starts the full request', async () => {
    const { controller, answer, reads } = patchable()
    const load = controller.load({ key: 'list' }, { first })
    const next = controller.load({ key: 'other' })
    expect(reads[0]!.signal?.aborted).toBe(true)
    answer(0, 'late', 1)
    expect(await load).toBe(false)
    answer(1, 'other', 2)
    await next
    expect(controller.state.snapshot?.value).toBe('other')
    expect(reads).toHaveLength(2)
  })

  it('keeps first-load retries when a click replaces a partial load', async () => {
    const { controller, answer, reads } = patchable()
    const load = controller.load({ key: 'list' }, { first })
    answer(0, 'page', 1)
    await Promise.resolve()
    const click = controller.load({ key: 'task' })
    expect(reads[1]!.signal?.aborted).toBe(true)
    expect(reads[2]!.retry).toBe(true)
    expect(reads[2]!.currentList).toBeUndefined()
    answer(1, 'old', 2)
    expect(await load).toBe(false)
    answer(2, 'task', 3)
    await click
    expect(controller.state.snapshot?.value).toBe('task')
  })

  it('keeps a failed first page read-only and retries without reusing it', async () => {
    const request = vi
      .fn<SnapshotRequest<TestIntent, TestSnapshot>>()
      .mockResolvedValueOnce({ status: 200, etag: 'page', snapshot: snapshot('page', 1) })
      .mockRejectedValueOnce(new Error('offline'))
      .mockResolvedValueOnce({ status: 200, etag: 'list', snapshot: snapshot('list', 2) })
    const controller = new SnapshotController(request, (intent) => intent.key)
    const intent = { key: 'list' }
    expect(await controller.load(intent, { first })).toBe(false)
    expect(controller.state).toMatchObject({
      partial: true,
      stale: true,
      canMutate: false,
      loading: false,
      snapshot: { value: 'page' },
    })
    expect(await controller.load(intent, { first })).toBe(true)
    expect(request.mock.calls[2]![0]).toEqual(intent)
    expect(controller.state.partial).toBe(false)
  })

  it('patches only the selected task and cursor, for the shown view, past older loads', async () => {
    const { controller, reads, answer, merge } = patchable()
    const load = controller.load({ key: 'list' })
    answer(0, 'list', 2)
    await load

    const newer = controller.patch({ key: 'task' }, merge)
    answer(1, 'task', 3)
    expect(await newer).toBe(true)
    expect(controller.state).toMatchObject({
      intent: { key: 'list' },
      etag: '"list"',
      cursor: 3,
      listBehind: true,
      snapshot: { value: 'list+task' },
    })

    const older = controller.patch({ key: 'task' }, merge)
    answer(2, 'older', 1)
    expect(await older).toBe(true)
    expect(controller.state.snapshot?.value).toBe('list+task')

    const reload = controller.load({ key: 'list' }, { full: true })
    const during = controller.patch({ key: 'task' }, merge)
    answer(4, 'during', 5)
    await during
    answer(3, 'reloaded', 4)
    await reload
    expect(controller.state).toMatchObject({
      cursor: 5,
      listBehind: false,
      snapshot: { value: 'reloaded+during' },
    })

    const later = controller.load({ key: 'list' }, { full: true })
    answer(5, 'restored', 1)
    await later
    expect(controller.state.snapshot?.value).toBe('restored')

    const late = controller.patch({ key: 'task' }, merge)
    const moved = controller.load({ key: 'other-list' })
    answer(7, 'other-list', 4)
    await moved
    answer(6, 'late', 9)
    expect(await late).toBe(false)
    expect(reads).toHaveLength(8)
    expect(controller.state).toMatchObject({ cursor: 4, snapshot: { value: 'other-list' } })
  })

  it('cancels a stalled task read when the list catches up', async () => {
    const { controller, reads, answer, merge } = patchable()
    const load = controller.load({ key: 'list' })
    answer(0, 'list', 1)
    await load
    const patch = controller.patch({ key: 'task' }, merge)
    const reload = controller.load({ key: 'list' }, { full: true })
    expect(reads[1]?.signal?.aborted).toBe(false)
    answer(2, 'list', 2)
    await reload
    expect(reads[1]?.signal?.aborted).toBe(true)
    answer(1, 'late', 3)
    expect(await patch).toBe(false)
  })

  it('drops a patch read that began before the data was cleared', async () => {
    const { controller, answer, merge } = patchable()
    const load = controller.load({ key: 'task' })
    answer(0, 'earlier', 2)
    await load
    const patch = controller.patch({ key: 'task' }, merge)

    // Signing in again clears, then loads the same route.
    controller.clear()
    const reload = controller.load({ key: 'task' })
    answer(2, 'signed-in', 3)
    await reload
    answer(1, 'earlier-task', 9)

    expect(await patch).toBe(false)
    expect(controller.state).toMatchObject({ cursor: 3, snapshot: { value: 'signed-in' } })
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

  it('marks authority stale after a failed load', async () => {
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

  it('keeps writes enabled for a full reload but not for another intent', async () => {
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
    expect(controller.state).toMatchObject({ loading: true, canMutate: true })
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

  it('keeps write authority for the same task across a graph toggle only', () => {
    const uid = '01J00000000000000000000001'
    const intent = (search: string) => {
      const route = parseRoute(new URL(`https://daemon.example/kata${search}`))
      if (route.kind === 'route-error') throw new Error('expected a Kata route')
      return snapshotRequestIntent(snapshotIntentForRoute(route))
    }
    const scope = '01J00000000000000000000009'
    const list = intent(`?scope=${scope}&issue=${uid}`)
    const board = intent(`?layout=board&scope=${scope}&issue=${uid}`)
    const graph = intent(`?scope=${scope}&issue=${uid}&graph=1`)

    expect(keepsEditingEnabled(list, graph)).toBe(true)
    expect(keepsEditingEnabled(graph, list)).toBe(true)
    expect(keepsEditingEnabled(board, graph)).toBe(false)
    expect(keepsEditingEnabled(graph, board)).toBe(false)
    expect(keepsEditingEnabled(graph, intent('?issue=01J00000000000000000000002&graph=1'))).toBe(
      false,
    )
  })

  it.each(['today', 'delegated'])(
    'keeps editing enabled while refreshing a task in %s',
    async (view) => {
      const route = parseRoute(new URL('https://daemon.example/kata?view=' + view))
      if (route.kind === 'route-error') throw new Error('expected a Kata route')
      const selected = {
        ...snapshotIntentForRoute(route),
        selectedIssueUID: '01J00000000000000000000001',
        includeHistory: true,
      }
      const open = { ...selected, view: 'all-open' }
      delete open.localDate
      const request: SnapshotRequest<UISnapshotIntent, TestSnapshot> = async () => ({
        status: 200 as const,
        etag: '"open"',
        snapshot: snapshot('task', 3),
      })
      const controller = new SnapshotController(request, uiSnapshotIntentKey, keepsEditingEnabled)
      await controller.load(open)
      void controller.load(selected)
      expect(controller.state).toMatchObject({ loading: true, canMutate: true })
    },
  )

  it('offers the held list when closing the graph after selecting another task', async () => {
    const request = vi.fn<SnapshotRequest<UISnapshotIntent, TestSnapshot>>(async (intent) => ({
      status: 200 as const,
      etag: '"graph"',
      snapshot: snapshot(intent.selectedIssueUID ?? '', 3),
    }))
    const controller = new SnapshotController(request, uiSnapshotIntentKey, selectsInSameList)
    const graph: UISnapshotIntent = {
      view: 'all-open',
      statuses: [],
      owners: [],
      labels: [],
      relationships: [],
      selectedIssueUID: '01J00000000000000000000001',
      includeGraph: true,
      includeHistory: true,
    }
    await controller.load(graph)
    const next = { ...graph, selectedIssueUID: '01J00000000000000000000002' }
    await controller.load(next)
    const held = controller.state.snapshot
    await controller.load({ ...next, includeGraph: false })

    expect(request.mock.calls[2]?.[2]).toBe(held)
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
    let held = reuseOpenSnapshotIntent(target, open)
    for (const selectedIssueUID of ['01J00000000000000000000001', '01J00000000000000000000002']) {
      const selection = { selectedIssueUID, includeHistory: true }
      const next = reuseOpenSnapshotIntent({ ...target, ...selection }, held)
      expect(next).toEqual({ ...open, ...selection })
      expect(selectsInSameList(held, next)).toBe(true)
      held = next
    }
    expect(selectsInSameList(held, open)).toBe(true)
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
      { selectedIssueUID: '01J00000000000000000000002', includeHistory: true, includeGraph: true },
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
      contract_version: '2',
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
  it('revalidates a short list with its limit until it grows to a full page', async () => {
    const route = parseRoute(new URL('https://daemon.example/kata'))
    if (route.kind === 'route-error') throw new Error('expected a Kata route')
    const intent = snapshotIntentForRoute(route)
    const sizes = [1, 1, 200, 201]
    const transport = vi.fn(async () => ({
      status: 200 as const,
      headers: new Headers({ ETag: 'short' }),
      data: {
        collection: Array(sizes.shift()).fill({}),
        list_version: 'v1',
        capabilities: { writable: true, updates: 'poll' },
      } as unknown as UISnapshot,
    }))
    const controller = new SnapshotController(
      createUISnapshotRequest(transport),
      uiSnapshotIntentKey,
    )
    await controller.load(intent, {
      first: { intent: { ...intent, preview: true }, trim: newestTopLevel },
    })
    await controller.load(intent)
    expect(transport).toHaveBeenNthCalledWith(
      2,
      expect.objectContaining({ limit: 200, preview: true }),
      expect.objectContaining({ headers: { 'If-None-Match': 'short' } }),
    )
    await controller.load({ ...intent, selectedIssueUID: 'task' })
    expect(transport).toHaveBeenNthCalledWith(
      3,
      expect.objectContaining({ limit: 200, preview: true, list_version: 'v1' }),
      expect.anything(),
    )
    expect(controller.state.snapshot?.collection).toHaveLength(201)
  })

  it('reuses All open for a Today click, then refreshes Today after a change', async () => {
    const route = parseRoute(new URL('https://daemon.example/kata?view=today'))
    if (route.kind === 'route-error') throw new Error('expected a Kata route')
    const today = snapshotIntentForRoute(route)
    const open = { ...today, view: 'all-open' }
    delete open.localDate
    const selected = {
      ...today,
      selectedIssueUID: '01J00000000000000000000001',
      includeHistory: true,
    }
    const transport = vi.fn(async () => ({
      status: 200 as const,
      headers: new Headers(),
      data: { list_reused: true, capabilities: { writable: true, updates: 'poll' } } as UISnapshot,
    }))
    const held = { list_version: 'v1', collection: [] } as unknown as UISnapshot
    const click = reuseOpenSnapshotIntent(selected, open)
    const result = await createUISnapshotRequest(transport)(
      click,
      { signal: new AbortController().signal, full: false },
      held,
    )
    expect(transport).toHaveBeenCalledWith(
      expect.objectContaining({
        view: 'all-open',
        list_version: 'v1',
        selected_issue_uid: selected.selectedIssueUID,
      }),
      expect.anything(),
    )
    if (result.status !== 200) throw new Error('expected a snapshot')
    expect(result.snapshot.collection).toBe(held.collection)
    const refresh = reuseOpenSnapshotIntent(selected, click)
    expect(refresh).toEqual(selected)
    const dismissed = reuseOpenSnapshotIntent(today, refresh)
    expect(dismissed).toEqual(today)
    expect(reuseOpenSnapshotIntent(open, dismissed)).toEqual(open)
  })

  it('keeps the current list and closed count when dismissing a task', async () => {
    const current = {
      list_version: 'v1',
      catalog: [],
      collection: [],
      collection_links: [],
      closed_total: 42,
    } as unknown as UISnapshot
    const transport = vi.fn(async () => ({
      status: 200 as const,
      headers: new Headers(),
      data: { list_reused: true, capabilities: { writable: true, updates: 'poll' } } as UISnapshot,
    }))
    const route = parseRoute(new URL('https://daemon.example/kata?layout=board'))
    if (route.kind === 'route-error') throw new Error('expected a Kata route')
    const result = await createUISnapshotRequest(transport)(
      snapshotIntentForRoute(route),
      { signal: new AbortController().signal, full: false },
      current,
    )
    expect(transport).toHaveBeenCalledWith(
      expect.objectContaining({ list_version: 'v1' }),
      expect.anything(),
    )
    if (result.status !== 200) throw new Error('expected a snapshot')
    expect(result.snapshot.collection).toBe(current.collection)
    expect(result.snapshot.collection_links).toBe(current.collection_links)
    expect(result.snapshot.catalog).toBe(current.catalog)
    expect(result.snapshot.closed_total).toBe(42)
  })

  it('delegates snapshot transport and query serialization to the generated client', async () => {
    const generatedRequest = vi.fn(async () => ({
      status: 200 as const,
      headers: new Headers({ ETag: '"snapshot"' }),
      data: {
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
        contract_version: '2',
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

// A controller whose reads are answered by hand, in the order they were sent.
function patchable() {
  const reads: Array<ReturnType<typeof deferredSnapshot>> = []
  const controller = new SnapshotController<TestIntent, TestSnapshot>(
    (_, options, currentList) => {
      const deferred = deferredSnapshot()
      deferred.signal = options.signal
      deferred.retry = options.retry
      deferred.currentList = currentList
      reads.push(deferred)
      return deferred.promise
    },
    (intent) => intent.key,
  )
  const answer = (index: number, value: string, cursor: number) =>
    reads[index]!.resolve({ status: 200, etag: `"${value}"`, snapshot: snapshot(value, cursor) })
  const merge = (shown: TestSnapshot, read: TestSnapshot) => ({
    ...shown,
    cursor: read.cursor,
    value: `${shown.value}+${read.value}`,
  })
  return { controller, reads, answer, merge }
}

function deferredSnapshot() {
  let resolve!: (value: { status: 200; etag: string; snapshot: TestSnapshot }) => void
  const promise = new Promise<{
    status: 200
    etag: string
    snapshot: TestSnapshot
  }>((done) => {
    resolve = done
  })
  return {
    promise,
    resolve,
    intent: undefined as TestIntent | undefined,
    retry: undefined as boolean | undefined,
    currentList: undefined as TestSnapshot | undefined,
    signal: undefined as AbortSignal | undefined,
  }
}

describe('withSelectedTask', () => {
  it('keeps the shown list and refuses a read without the same task', () => {
    const selected = { state: 'available', issue: { uid: 'task' } }
    const shown = {
      cursor: 2,
      collection: [],
      list_version: 'v2',
      selected: { state: 'available', issue: { uid: 'task', title: 'Old' } },
    } as unknown as UISnapshot
    const read = { cursor: 3, collection: [{}], selected } as unknown as UISnapshot

    expect(withSelectedTask(shown, read)).toEqual({ ...shown, cursor: 3, selected })
    expect(
      withSelectedTask(shown, { cursor: 3, selected: { state: 'deleted' } } as UISnapshot),
    ).toBeUndefined()
    const other = { ...shown, selected: { state: 'available', issue: { uid: 'other' } } }
    expect(withSelectedTask(other as unknown as UISnapshot, read)).toBeUndefined()
  })
})
