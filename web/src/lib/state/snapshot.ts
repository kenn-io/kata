import type { UISnapshotResponseBody } from '../api/generated'
import { readUISnapshot, type ReadUISnapshotParams } from '../api/generated'
import { AuthenticationRequiredError, isAuthenticationRequiredError } from '../auth/session'
import { assertValidIssueScopedCapabilities } from '../auth/scopedAuthority'
import { defaultDoneLimit, logbookPageSize } from '../kata/doneLimits'
import type { KataRoute } from '../router'

export interface SnapshotAuthority {
  cursor: number
  capabilities: {
    writable: boolean
    updates: 'sse' | 'poll'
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
  currentList?: TSnapshot,
) => Promise<SnapshotResponse<TSnapshot>>

export interface SnapshotState<TIntent, TSnapshot extends SnapshotAuthority> {
  generation: number
  intent: TIntent | undefined
  snapshot: TSnapshot | undefined
  etag: string | undefined
  cursor: number
  partial: boolean
  loading: boolean
  stale: boolean
  error: string | undefined
  canMutate: boolean
  authenticationRequired: boolean
  /** A write was read back on its own and no list load has arrived since. */
  listBehind: boolean
}

interface LoadOptions<TIntent, TSnapshot> {
  full?: boolean
  first?: {
    intent: TIntent
    // Undefined means complete; null means wait for the full list without showing a preview.
    trim: (page: TSnapshot) => TSnapshot | null | undefined
  }
}

type StateListener<TIntent, TSnapshot extends SnapshotAuthority> = (
  state: Readonly<SnapshotState<TIntent, TSnapshot>>,
) => void

export class SnapshotController<TIntent, TSnapshot extends SnapshotAuthority> {
  readonly #request: SnapshotRequest<TIntent, TSnapshot>
  readonly #key: (intent: TIntent) => string
  readonly #sameList: (accepted: TIntent, requested: TIntent) => boolean
  readonly #listeners = new Set<StateListener<TIntent, TSnapshot>>()
  #abort: AbortController | undefined
  #acceptedKey = ''
  #latestLoad: Promise<boolean> | undefined
  // Cancel pending patch reads when the list is replaced or cleared.
  #cleared = new AbortController()
  // The last read patched in, for a load that was already in flight then.
  #patched:
    | { generation: number; cursor: number; apply: (shown: TSnapshot) => TSnapshot | undefined }
    | undefined

  state: SnapshotState<TIntent, TSnapshot> = {
    generation: 0,
    intent: undefined,
    snapshot: undefined,
    etag: undefined,
    cursor: 0,
    partial: false,
    loading: false,
    stale: false,
    error: undefined,
    canMutate: false,
    authenticationRequired: false,
    listBehind: false,
  }

  constructor(
    request: SnapshotRequest<TIntent, TSnapshot>,
    key: (intent: TIntent) => string,
    sameList: (accepted: TIntent, requested: TIntent) => boolean = () => false,
  ) {
    this.#request = request
    this.#key = key
    this.#sameList = sameList
  }

  subscribe(listener: StateListener<TIntent, TSnapshot>): () => void {
    this.#listeners.add(listener)
    return () => this.#listeners.delete(listener)
  }

  load(intent: TIntent, options: LoadOptions<TIntent, TSnapshot> = {}): Promise<boolean> {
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

  async #load(intent: TIntent, options: LoadOptions<TIntent, TSnapshot>): Promise<boolean> {
    const generation = this.state.generation + 1
    const requestedKey = this.#key(intent)
    this.#abort?.abort()
    const abort = new AbortController()
    this.#abort = abort
    const sameAuthority = requestedKey === this.#acceptedKey
    // A full reload still shows loading, but the shown list stays writable
    // until the reload fails or the daemon reports a change in access.
    const usable = this.state.snapshot !== undefined && !this.state.stale && !this.state.partial
    const revalidation = options.full !== true && sameAuthority && usable
    const selection = this.state.intent !== undefined && this.#sameList(this.state.intent, intent)
    this.#setState({
      ...this.state,
      generation,
      loading: !revalidation,
      error: undefined,
      canMutate: usable && (sameAuthority || selection) && this.state.canMutate,
      authenticationRequired: false,
    })

    try {
      const requestOptions: SnapshotRequestOptions = {
        signal: abort.signal,
        full: options.full === true,
        retry: this.state.snapshot === undefined || this.state.partial,
      }
      if (sameAuthority && this.state.etag && !requestOptions.full) {
        requestOptions.etag = this.state.etag
      }
      const currentList = usable && !requestOptions.full ? this.state.snapshot : undefined
      const first = this.state.snapshot === undefined ? options.first : undefined
      let response = await this.#request(first ? first.intent : intent, requestOptions, currentList)
      if (first && response.status === 200) {
        if (abort.signal.aborted || generation !== this.state.generation) return false
        const page = first.trim(response.snapshot)
        if (page) {
          this.#setState({
            ...this.state,
            snapshot: Object.freeze(page),
            cursor: page.cursor,
            partial: true,
          })
        }
        if (page !== undefined) {
          response = await this.#request(intent, requestOptions)
        }
      }
      if (abort.signal.aborted || generation !== this.state.generation) return false

      if (response.status === 304) {
        if (requestOptions.full || !sameAuthority || !this.state.snapshot) {
          this.#setFailure(generation)
          return false
        }
        this.#setState({
          ...this.state,
          loading: false,
          stale: false,
          error: undefined,
          listBehind: false,
          etag: response.etag ?? this.state.etag,
          canMutate: this.state.snapshot.capabilities.writable,
          authenticationRequired: false,
        })
        return true
      }

      this.#cleared.abort()
      this.#cleared = new AbortController()
      this.#acceptedKey = requestedKey
      // A load begun before a newer read was patched in must not undo it.
      const patched = this.#patched
      const snapshot = Object.freeze(
        (patched && generation <= patched.generation && response.snapshot.cursor < patched.cursor
          ? patched.apply(response.snapshot)
          : undefined) ?? response.snapshot,
      )
      this.#setState({
        generation,
        intent,
        snapshot,
        etag: response.etag,
        cursor: snapshot.cursor,
        partial: false,
        loading: false,
        stale: false,
        error: undefined,
        canMutate: snapshot.capabilities.writable,
        authenticationRequired: false,
        listBehind: false,
      })
      return true
    } catch (error) {
      if (abort.signal.aborted || generation !== this.state.generation) return false
      if (isAuthenticationRequiredError(error)) {
        this.#setAuthenticationRequired(generation)
        return false
      }
      this.#setFailure(generation)
      return false
    }
  }

  // After a write, reads part of the shown view again and merges it in without
  // aborting a load in flight. Resolves true once the shown snapshot is as new
  // as the read. The list stays marked behind until a load is accepted.
  async patch(
    intent: TIntent,
    merge: (shown: TSnapshot, read: TSnapshot) => TSnapshot | undefined,
  ): Promise<boolean> {
    if (this.state.intent === undefined) return false
    const shownKey = this.#key(this.state.intent)
    this.#setState({ ...this.state, listBehind: true })
    const { signal } = this.#cleared
    let response: SnapshotResponse<TSnapshot>
    try {
      response = await this.#request(intent, { signal, full: true })
    } catch {
      return false
    }
    if (signal.aborted) return false
    const { intent: current, snapshot } = this.state
    if (response.status !== 200 || current === undefined || snapshot === undefined) return false
    if (this.#key(current) !== shownKey) return false
    const merged = merge(snapshot, response.snapshot)
    if (!merged) return false
    if (this.state.cursor >= merged.cursor) return true
    this.#patched = {
      generation: this.state.generation,
      cursor: merged.cursor,
      apply: (older) => merge(older, response.snapshot),
    }
    this.#setState({
      ...this.state,
      snapshot: Object.freeze(merged),
      cursor: merged.cursor,
      canMutate: this.state.canMutate && response.snapshot.capabilities.writable,
    })
    return true
  }

  abort(): void {
    this.#abort?.abort()
  }

  clear(): void {
    this.#abort?.abort()
    this.#abort = undefined
    this.#cleared.abort()
    this.#cleared = new AbortController()
    this.#acceptedKey = ''
    this.#setState({
      generation: this.state.generation + 1,
      intent: undefined,
      snapshot: undefined,
      etag: undefined,
      cursor: 0,
      partial: false,
      loading: false,
      stale: false,
      error: undefined,
      canMutate: false,
      authenticationRequired: false,
      listBehind: false,
    })
  }

  markAuthenticationRequired(): void {
    this.#abort?.abort()
    this.#setAuthenticationRequired(this.state.generation)
  }

  markFailure(message?: string): void {
    this.#abort?.abort()
    this.#setFailure(this.state.generation + 1, message)
  }

  #setFailure(generation: number, message = "Couldn't load workspace"): void {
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
}

export type UISnapshot = UISnapshotResponseBody

export const firstPageSize = 200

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
  preview?: boolean
  limit?: number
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
  // Reuse default open rows for clicks, but refresh a selected task in its smaller view.
  if (
    loaded?.view === 'all-open' &&
    (!request.selectedIssueUID || request.selectedIssueUID !== loaded.selectedIssueUID) &&
    isOpenSubview(request.view) &&
    !request.text &&
    request.closedLimit === undefined &&
    !request.statuses.length &&
    !request.owners.length &&
    !request.labels.length &&
    !request.relationships.length
  ) {
    const open = { ...request, view: 'all-open' }
    delete open.localDate
    if (selectsInSameList(loaded, open)) return open
  }
  return request
}

// Filters a snapshot of every project to one project the way the daemon's
// project view does: that project's issues, and the links with an endpoint
// among them.
export function projectUISnapshot<T extends Pick<UISnapshot, 'collection' | 'collection_links'>>(
  snapshot: T,
  projectUID: string,
): T {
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

// Puts a task read on its own into a snapshot that shows the same task. The
// list and everything loaded with it stay as they are.
export function withSelectedTask(shown: UISnapshot, read: UISnapshot): UISnapshot | undefined {
  const selected = read.selected
  if (!selected?.issue || shown.selected?.issue?.uid !== selected.issue.uid) return undefined
  return { ...shown, selected, cursor: read.cursor }
}

export function uiSnapshotIntentKey(intent: UISnapshotIntent): string {
  return JSON.stringify(intent)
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

// Opening or closing the graph of the selected task keeps it writable. Opening a
// graph from the board changes the list and replaces the detail pane, which would
// discard a draft, so it doesn't count.
export function keepsEditingEnabled(
  accepted: UISnapshotIntent,
  requested: UISnapshotIntent,
): boolean {
  return (
    selectsInSameList(accepted, requested) ||
    (accepted.includeGraph !== requested.includeGraph &&
      accepted.selectedIssueUID === requested.selectedIssueUID &&
      collectionIntentKey(accepted) === collectionIntentKey(requested)) ||
    (accepted.view === 'all-open' &&
      isOpenSubview(requested.view) &&
      !accepted.includeGraph &&
      !requested.includeGraph &&
      accepted.daemonID === requested.daemonID &&
      accepted.selectedIssueUID !== undefined &&
      accepted.selectedIssueUID === requested.selectedIssueUID)
  )
}

type ReadUISnapshot = typeof readUISnapshot

export function createUISnapshotRequest(
  request: ReadUISnapshot = readUISnapshot,
): SnapshotRequest<UISnapshotIntent, UISnapshot> {
  // A short first page is complete. Revalidate it with the same preview request.
  const shortLists = new WeakMap<UISnapshot['collection'], string>()
  const read = snapshotReader(request)
  return async (intent, options, currentList) => {
    const recheck =
      currentList &&
      !intent.limit &&
      shortLists.get(currentList.collection) === collectionIntentKey(intent)
    const query = recheck ? { ...intent, preview: true } : intent
    const response = await read(query, options, currentList)
    if (response.status === 200 && query.preview) {
      if (response.snapshot.collection.length < firstPageSize) {
        const list = { ...query }
        delete list.preview
        shortLists.set(response.snapshot.collection, collectionIntentKey(list))
      } else if (recheck) {
        // The list grew. Don't accept the page as the entire list.
        return read(intent, { signal: options.signal, full: true })
      }
    }
    return response
  }
}

function snapshotReader(request: ReadUISnapshot): SnapshotRequest<UISnapshotIntent, UISnapshot> {
  return async (intent, options, currentList) => {
    const params: ReadUISnapshotParams = {
      view: intent.view,
      status: intent.statuses,
      owner: intent.owners,
      label: intent.labels,
      relationship: intent.relationships as NonNullable<ReadUISnapshotParams['relationship']>,
      include_graph: intent.includeGraph,
      include_history: intent.includeHistory,
      ...(intent.preview ? { preview: true, limit: firstPageSize } : {}),
    }
    if (intent.projectUID) params.project_uid = intent.projectUID
    if (intent.text) params.text = intent.text
    if (intent.selectedIssueUID) params.selected_issue_uid = intent.selectedIssueUID
    if (currentList?.list_version) params.list_version = currentList.list_version
    if (intent.localDate) params.local_date = intent.localDate
    if (intent.timeZone) params.time_zone = intent.timeZone
    if (intent.closedLimit) params.closed_limit = intent.closedLimit
    if (intent.limit) params.limit = intent.limit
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
    if (status !== 200) throw new Error('Snapshot unavailable')
    const snapshot = response.data as UISnapshot
    assertValidIssueScopedCapabilities(snapshot.capabilities, 'Invalid issue-scoped authority')
    if (snapshot.list_reused && currentList) {
      if (currentList.closed_total !== undefined) snapshot.closed_total = currentList.closed_total
      snapshot.catalog = currentList.catalog
      snapshot.collection = currentList.collection
      snapshot.collection_links = currentList.collection_links
    }
    return {
      status: 200,
      etag: response.headers.get('ETag') ?? '',
      snapshot,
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
