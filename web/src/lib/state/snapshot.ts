import type { UISnapshotResponseBody } from '../api/generated'
import { readUISnapshot, type ReadUISnapshotParams } from '../api/generated'
import { AuthenticationRequiredError, isAuthenticationRequiredError } from '../auth/session'
import { assertValidIssueScopedCapabilities } from '../auth/scopedAuthority'
import { defaultDoneLimit, logbookPageSize } from '../kata/doneLimits'
import type { KataRoute } from '../router'

class SnapshotAccessDeniedError extends Error {}

export interface SnapshotAuthority {
  cursor: number
  capabilities: {
    writable: boolean
    updates: 'sse' | 'poll'
    expires_at?: string
  }
}

export interface SnapshotRequestOptions {
  signal: AbortSignal
  etag?: string
  full: boolean
  retry?: boolean
}

export type SnapshotResponse<TSnapshot> =
  | { status: 200; etag: string; snapshot: TSnapshot }
  | { status: 304; etag?: string }

export type SnapshotRequest<TIntent, TSnapshot> = (
  intent: TIntent,
  options: SnapshotRequestOptions,
) => Promise<SnapshotResponse<TSnapshot>>

export interface SnapshotState<TIntent, TSnapshot extends SnapshotAuthority> {
  generation: number
  intent: TIntent | undefined
  snapshot: TSnapshot | undefined
  etag: string | undefined
  cursor: number
  loading: boolean
  stale: boolean
  error: string | undefined
  canMutate: boolean
  authenticationRequired: boolean
}

type StateListener<TIntent, TSnapshot extends SnapshotAuthority> = (
  state: Readonly<SnapshotState<TIntent, TSnapshot>>,
) => void

export class SnapshotController<TIntent, TSnapshot extends SnapshotAuthority> {
  readonly #request: SnapshotRequest<TIntent, TSnapshot>
  readonly #key: (intent: TIntent) => string
  readonly #sameList: (accepted: TIntent, requested: TIntent) => boolean
  readonly #cacheSlot: (intent: TIntent) => string | undefined
  readonly #cache = new Map<string, { key: string; snapshot: TSnapshot; etag: string }>()
  #expiryTimer: ReturnType<typeof setTimeout> | undefined
  #fullRequired = false
  readonly #listeners = new Set<StateListener<TIntent, TSnapshot>>()
  #abort: AbortController | undefined
  #acceptedKey = ''
  #latestLoad: Promise<boolean> | undefined

  state: SnapshotState<TIntent, TSnapshot> = {
    generation: 0,
    intent: undefined,
    snapshot: undefined,
    etag: undefined,
    cursor: 0,
    loading: false,
    stale: false,
    error: undefined,
    canMutate: false,
    authenticationRequired: false,
  }

  constructor(
    request: SnapshotRequest<TIntent, TSnapshot>,
    key: (intent: TIntent) => string,
    sameList: (accepted: TIntent, requested: TIntent) => boolean = () => false,
    cacheSlot: (intent: TIntent) => string | undefined = () => undefined,
  ) {
    this.#request = request
    this.#key = key
    this.#sameList = sameList
    this.#cacheSlot = cacheSlot
  }

  subscribe(listener: StateListener<TIntent, TSnapshot>): () => void {
    this.#listeners.add(listener)
    return () => this.#listeners.delete(listener)
  }

  load(intent: TIntent, options: { full?: boolean } = {}): Promise<boolean> {
    this.#latestLoad = this.#load(intent, options)
    return this.#latestLoad
  }

  // Resolves once the newest load has finished, including any that replaced
  // the one in flight when this was called.
  async settled(): Promise<void> {
    let awaited: Promise<boolean> | undefined
    while (awaited !== this.#latestLoad) {
      awaited = this.#latestLoad
      await awaited
    }
  }

  async #load(intent: TIntent, options: { full?: boolean }): Promise<boolean> {
    if (this.state.snapshot && !this.#unexpired(this.state.snapshot)) {
      const fullRequired = this.#fullRequired
      this.clear()
      this.#fullRequired = fullRequired
    }
    if ([...this.#cache.values()].some((entry) => !this.#unexpired(entry.snapshot)))
      this.#cache.clear()
    if (options.full) {
      this.#fullRequired = true
      this.#cache.clear()
    }
    const full = this.#fullRequired
    const generation = this.state.generation + 1
    const requestedKey = this.#key(intent)
    const slot = this.#cacheSlot(intent)
    let cached = slot ? this.#cache.get(slot) : undefined
    if (cached && (!this.#unexpired(cached.snapshot) || cached.key !== requestedKey))
      cached = undefined
    this.#abort?.abort()
    const abort = new AbortController()
    this.#abort = abort
    const sameAuthority =
      requestedKey === this.#acceptedKey &&
      this.state.snapshot !== undefined &&
      this.#unexpired(this.state.snapshot)
    // Revalidating the shown intent keeps it usable: a 304 or a newer copy of
    // the same intent replaces it, and a failure still withdraws authority. A
    // full reload or another intent hides authority until its snapshot arrives.
    const usable = !full && this.state.snapshot !== undefined && !this.state.stale
    const revalidation = sameAuthority && usable
    // Selecting another task in the shown list keeps that list's write
    // authority: the list and its projects stay as they are while the selected
    // task's detail loads.
    const selection =
      usable && this.state.intent !== undefined && this.#sameList(this.state.intent, intent)
    this.#setState({
      ...this.state,
      generation,
      loading: !revalidation,
      error: undefined,
      canMutate: (revalidation || selection) && this.state.canMutate,
      authenticationRequired: false,
    })

    try {
      const requestOptions: SnapshotRequestOptions = {
        signal: abort.signal,
        full,
        retry: this.state.snapshot === undefined,
      }
      if (sameAuthority && this.state.etag && !requestOptions.full) {
        requestOptions.etag = this.state.etag
      } else if (cached && !requestOptions.full) {
        requestOptions.etag = cached.etag
      }
      const response = await this.#request(intent, requestOptions)
      if (abort.signal.aborted || generation !== this.state.generation) return false

      if (response.status === 304) {
        const restored = sameAuthority ? this.state.snapshot : cached?.snapshot
        if (
          requestOptions.full ||
          !requestOptions.etag ||
          !restored ||
          (!sameAuthority && (!slot || this.#cache.get(slot) !== cached)) ||
          !this.#unexpired(restored)
        ) {
          this.#setFailure(generation)
          return false
        }
        this.#acceptedKey = requestedKey
        if (slot)
          this.#cache.set(slot, {
            key: requestedKey,
            snapshot: restored,
            etag: response.etag ?? requestOptions.etag,
          })
        this.#setState({
          ...this.state,
          intent,
          snapshot: restored,
          cursor: restored.cursor,
          loading: false,
          stale: false,
          error: undefined,
          etag: response.etag ?? requestOptions.etag,
          canMutate: restored.capabilities.writable,
          authenticationRequired: false,
        })
        this.#scheduleExpiry()
        return true
      }

      this.#acceptedKey = requestedKey
      const snapshot = Object.freeze(response.snapshot)
      if (!this.#unexpired(snapshot)) {
        const fullRequired = this.#fullRequired
        this.clear()
        this.#fullRequired = fullRequired
        this.#setFailure(this.state.generation, 'Workspace access expired')
        return false
      }
      if (full) this.#fullRequired = false
      if (slot && response.etag) {
        this.#cache.set(slot, { key: requestedKey, snapshot, etag: response.etag })
      } else if (slot) {
        this.#cache.delete(slot)
      }
      this.#setState({
        generation,
        intent,
        snapshot,
        etag: response.etag,
        cursor: snapshot.cursor,
        loading: false,
        stale: false,
        error: undefined,
        canMutate: snapshot.capabilities.writable,
        authenticationRequired: false,
      })
      this.#scheduleExpiry()
      return true
    } catch (error) {
      if (abort.signal.aborted || generation !== this.state.generation) return false
      if (isAuthenticationRequiredError(error)) {
        const fullRequired = this.#fullRequired
        this.clear()
        this.#fullRequired = fullRequired
        this.#setAuthenticationRequired(this.state.generation)
        return false
      }
      if (error instanceof SnapshotAccessDeniedError) {
        const fullRequired = this.#fullRequired
        this.clear()
        this.#fullRequired = fullRequired
        this.#setFailure(this.state.generation)
        return false
      }
      this.#setFailure(generation)
      return false
    }
  }

  abort(): void {
    this.#abort?.abort()
    if (this.#expiryTimer !== undefined) clearTimeout(this.#expiryTimer)
    this.#expiryTimer = undefined
  }

  // A roster change invalidates inactive lists and any request using them.
  // Keep the displayed workspace mounted so its daemon switcher remains usable.
  invalidateCache(authorityChanged: boolean): void {
    this.#cache.clear()
    this.#abort?.abort()
    if (authorityChanged) {
      this.#acceptedKey = ''
      this.#fullRequired = true
    }
    const stale = this.state.stale || authorityChanged || this.state.loading
    this.#setState({
      ...this.state,
      generation: this.state.generation + 1,
      loading: false,
      stale,
      canMutate: stale ? false : this.state.canMutate,
    })
    this.#scheduleExpiry()
  }

  clear(): void {
    this.#abort?.abort()
    if (this.#expiryTimer !== undefined) clearTimeout(this.#expiryTimer)
    this.#expiryTimer = undefined
    this.#abort = undefined
    this.#acceptedKey = ''
    this.#cache.clear()
    this.#fullRequired = false
    this.#setState({
      generation: this.state.generation + 1,
      intent: undefined,
      snapshot: undefined,
      etag: undefined,
      cursor: 0,
      loading: false,
      stale: false,
      error: undefined,
      canMutate: false,
      authenticationRequired: false,
    })
  }

  markAuthenticationRequired(): void {
    const fullRequired = this.#fullRequired
    this.clear()
    this.#fullRequired = fullRequired
    this.#setAuthenticationRequired(this.state.generation)
  }

  markFailure(message?: string): void {
    this.#abort?.abort()
    this.#setFailure(this.state.generation + 1, message)
  }

  #setFailure(generation: number, message = "Couldn't load workspace"): void {
    this.#cache.clear()
    this.#acceptedKey = ''
    this.#setState({
      ...this.state,
      generation,
      loading: false,
      stale: this.state.snapshot !== undefined,
      error: message,
      canMutate: false,
      authenticationRequired: false,
    })
  }

  #setAuthenticationRequired(generation: number): void {
    this.#cache.clear()
    this.#acceptedKey = ''
    this.#setState({
      ...this.state,
      generation,
      loading: false,
      stale: this.state.snapshot !== undefined,
      error: 'Authentication required',
      canMutate: false,
      authenticationRequired: true,
    })
  }

  #setState(state: SnapshotState<TIntent, TSnapshot>): void {
    this.state = state
    for (const listener of this.#listeners) listener(state)
  }

  #unexpired(snapshot: TSnapshot): boolean {
    const expiry = snapshot.capabilities.expires_at
    return (
      expiry === undefined ||
      (Number.isFinite(Date.parse(expiry)) && Date.parse(expiry) > Date.now())
    )
  }

  #scheduleExpiry(): void {
    if (this.#expiryTimer !== undefined) clearTimeout(this.#expiryTimer)
    const snapshots = [...this.#cache.values()].map((entry) => entry.snapshot)
    if (this.state.snapshot) snapshots.push(this.state.snapshot)
    const expiries = snapshots
      .map((snapshot) => Date.parse(snapshot.capabilities.expires_at ?? ''))
      .filter(Number.isFinite)
    if (!expiries.length) {
      this.#expiryTimer = undefined
      return
    }
    const delay = Math.min(2_147_483_647, Math.max(0, Math.min(...expiries) - Date.now()))
    this.#expiryTimer = setTimeout(() => {
      this.#expiryTimer = undefined
      const expiredCache = [...this.#cache.values()].some(
        (entry) => !this.#unexpired(entry.snapshot),
      )
      if (expiredCache) this.#cache.clear()
      if (this.state.snapshot && !this.#unexpired(this.state.snapshot)) {
        const fullRequired = this.#fullRequired
        this.clear()
        this.#fullRequired = fullRequired
        this.#setFailure(this.state.generation, 'Workspace access expired')
      } else {
        this.#scheduleExpiry()
      }
    }, delay)
  }
}

export type UISnapshot = UISnapshotResponseBody

export interface UISnapshotIntent {
  daemonID?: string
  view: string
  projectUID?: string
  statuses: string[]
  owners: string[]
  labels: string[]
  relationships: string[]
  text?: string
  selectedIssueUID?: string
  includeGraph: boolean
  includeHistory: boolean
  localDate?: string
  timeZone?: string
  /** Board only: how many of the most recently closed issues to load. */
  closedLimit?: number
}

export function snapshotIntentForRoute(
  route: Exclude<KataRoute, { kind: 'route-error' }>,
  now: Date = new Date(),
  timeZone: string = Intl.DateTimeFormat().resolvedOptions().timeZone,
  options: { closedLimit?: number; logbookLimit?: number | 'all' } = {},
): UISnapshotIntent {
  if (route.view === 'settings') {
    return {
      view: 'all-open',
      statuses: [],
      owners: [],
      labels: [],
      relationships: [],
      includeGraph: false,
      includeHistory: false,
      timeZone,
    }
  }
  const resolvedView = route.view ?? (route.projectUID || route.issueUID ? 'all-open' : 'inbox')
  // Inbox, Scheduled, Needs attention, and the board are assembled in the
  // browser from every open issue, so they share the all-open collection
  // instead of server-side view filters.
  const view =
    route.board ||
    resolvedView === 'inbox' ||
    resolvedView === 'scheduled' ||
    resolvedView === 'attention'
      ? 'all-open'
      : resolvedView
  // The board's Closed column needs closed issues beside the open ones.
  const statuses =
    route.board && route.filters.status.length === 0 ? ['all'] : [...route.filters.status]
  const intent: UISnapshotIntent = {
    view,
    statuses,
    owners: [...route.filters.owner],
    labels: [...route.filters.label],
    relationships: [...route.filters.relationship],
    includeGraph: Boolean(route.issueUID) && route.graph,
    includeHistory: Boolean(route.issueUID),
    timeZone,
  }
  if (route.projectUID) intent.projectUID = route.projectUID
  if (route.issueUID) intent.selectedIssueUID = route.issueUID
  if (route.board) intent.closedLimit = options.closedLimit ?? defaultDoneLimit
  if (view === 'logbook' && options.logbookLimit !== 'all')
    intent.closedLimit = options.logbookLimit ?? logbookPageSize
  if (route.filters.text) intent.text = route.filters.text
  if (intent.view === 'today') {
    intent.localDate = localDate(now, timeZone)
  }
  return intent
}

export function isOpenSubview(view: string | undefined): boolean {
  return view === 'delegated' || view === 'today'
}

// The daemon's list for one project is its list for every project filtered to
// that project, so the browser requests every project and filters locally.
// Moving between projects then needs no request. Paged views and text searches
// keep the project: the daemon pages its closed issues, and another project's
// word matches must not stop its meaning search.
export function snapshotRequestIntent(intent: UISnapshotIntent): UISnapshotIntent {
  if (intent.view === 'logbook' || intent.closedLimit !== undefined || intent.text)
    return { ...intent }
  const request = { ...intent }
  delete request.projectUID
  return request
}

export function reuseOpenSnapshotIntent(
  request: UISnapshotIntent,
  loaded?: UISnapshotIntent,
): UISnapshotIntent {
  // Only the default open rows have the same membership in the browser and
  // on the server. Keep the smaller server view on cold entry.
  if (
    loaded?.view === 'all-open' &&
    isOpenSubview(request.view) &&
    !request.selectedIssueUID &&
    !request.text &&
    request.closedLimit === undefined &&
    !request.statuses.length &&
    !request.owners.length &&
    !request.labels.length &&
    !request.relationships.length
  ) {
    const open = { ...request, view: 'all-open' }
    delete open.localDate
    if (uiSnapshotIntentKey(open) === uiSnapshotIntentKey(loaded)) return loaded
  }
  return request
}

// Filters a snapshot of every project to one project the way the daemon's
// project view does: that project's issues, and the links with an endpoint
// among them.
export function projectUISnapshot(snapshot: UISnapshot, projectUID: string): UISnapshot {
  const collection = snapshot.collection.filter((issue) => issue.project_uid === projectUID)
  const uids = new Set(collection.map((issue) => issue.uid))
  return {
    ...snapshot,
    collection,
    collection_links: snapshot.collection_links.filter(
      (link) => uids.has(link.from_issue_uid) || uids.has(link.to_issue_uid),
    ),
  }
}

export function uiSnapshotIntentKey(intent: UISnapshotIntent): string {
  return JSON.stringify(intent)
}

export function cacheableListSlot(intent: UISnapshotIntent): string | undefined {
  if (intent.selectedIssueUID || intent.includeGraph || intent.includeHistory) return undefined
  if (intent.view === 'all-open' && intent.closedLimit === undefined) return 'all-open'
  if (intent.view === 'logbook' && intent.closedLimit === logbookPageSize) return 'logbook'
  return undefined
}

// Names the task list an intent loads, ignoring which task it selects. Two
// routes with the same key show the same list.
export function collectionIntentKey(intent: UISnapshotIntent): string {
  // JSON.stringify drops the undefined fields.
  return JSON.stringify({
    ...intent,
    selectedIssueUID: undefined,
    includeGraph: undefined,
    includeHistory: undefined,
  })
}

// Reports whether the requested intent shows the accepted list with only its
// selected task changed. A graph loads more than the list, so it never counts.
export function selectsInSameList(
  accepted: UISnapshotIntent,
  requested: UISnapshotIntent,
): boolean {
  return (
    !accepted.includeGraph &&
    !requested.includeGraph &&
    collectionIntentKey(accepted) === collectionIntentKey(requested)
  )
}

type ReadUISnapshot = typeof readUISnapshot

export function createUISnapshotRequest(
  request: ReadUISnapshot = readUISnapshot,
): SnapshotRequest<UISnapshotIntent, UISnapshot> {
  return async (intent, options) => {
    const params: ReadUISnapshotParams = {
      view: intent.view,
      status: intent.statuses,
      owner: intent.owners,
      label: intent.labels,
      relationship: intent.relationships as NonNullable<ReadUISnapshotParams['relationship']>,
      include_graph: intent.includeGraph,
      include_history: intent.includeHistory,
    }
    if (intent.projectUID) params.project_uid = intent.projectUID
    if (intent.text) params.text = intent.text
    if (intent.selectedIssueUID) params.selected_issue_uid = intent.selectedIssueUID
    if (intent.localDate) params.local_date = intent.localDate
    if (intent.timeZone) params.time_zone = intent.timeZone
    if (intent.closedLimit) params.closed_limit = intent.closedLimit
    const response = await request(params, {
      signal: options.signal,
      ...(options.retry ? { retry: true } : {}),
      ...(options.etag ? { headers: { 'If-None-Match': options.etag } } : {}),
    })
    const status: number = response.status
    if (status === 304) {
      const etag = response.headers.get('ETag')
      return etag ? { status: 304, etag } : { status: 304 }
    }
    if (status === 401) throw new AuthenticationRequiredError('Snapshot unavailable')
    const error = response.data as { error?: { code?: string } } | undefined
    if (status === 403 || (status === 502 && error?.error?.code === 'daemon_auth_required'))
      throw new SnapshotAccessDeniedError('Snapshot unavailable')
    if (status !== 200) throw new Error('Snapshot unavailable')
    if ((response.data as UISnapshot).contract_version !== '3')
      throw new SnapshotAccessDeniedError('Unsupported snapshot contract')
    assertValidIssueScopedCapabilities(
      (response.data as UISnapshot).capabilities,
      'Invalid issue-scoped authority',
    )
    return {
      status: 200,
      etag: response.headers.get('ETag') ?? '',
      snapshot: response.data as UISnapshot,
    }
  }
}

function localDate(now: Date, timeZone: string): string {
  const parts = new Intl.DateTimeFormat('en', {
    timeZone,
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
  }).formatToParts(now)
  const value = (type: Intl.DateTimeFormatPartTypes) =>
    parts.find((part) => part.type === type)?.value ?? ''
  return `${value('year')}-${value('month')}-${value('day')}`
}
