<script lang="ts">
  import { Button, cleanupTheme, initTheme, setThemeMode, Spinner } from '@kenn-io/kit-ui'
  import { startBrowserTelemetry } from '@kenn-io/kit-ui/utils/browser-telemetry'
  import { onMount } from 'svelte'
  import { SvelteMap } from 'svelte/reactivity'

  import { commentRetryIdentity } from './lib/kata/commentRetry'
  import { TaskDrafts } from './lib/kata/taskDrafts'
  import type {
    KataCommentReplyIntent,
    KataCreatedProject,
    KataTaskSummary,
  } from './lib/kata/types'
  import { searchTaskReferences } from './lib/kata/referenceSearch'
  import { webActor } from './lib/kata/attention'
  import { createULID } from './lib/ulid'
  import { defaultDoneLimit, maxDoneLimit, type BoardMovePlan } from './lib/kata/board'
  import { logbookPageSize } from './lib/kata/doneLimits'
  import { newestTopLevel } from './lib/kata/view'
  import { sortSetting } from './lib/kata/sort'
  import { loadKataTaskColumnVisibility } from './lib/kata/columns'
  import AppShell from './components/AppShell.svelte'
  import PromoNotice from './components/PromoNotice.svelte'
  import KataDaemonSwitcher from './components/KataDaemonSwitcher.svelte'
  import LaunchHint from './components/LaunchHint.svelte'
  import type { MatchingTask } from './components/MatchingTasks.svelte'
  import LoginView from './components/LoginView.svelte'
  import RouteError from './components/RouteError.svelte'
  import StatusPage from './components/shared/StatusPage.svelte'
  import VersionMismatch from './components/VersionMismatch.svelte'
  import { createCredentialedFetch, orvalFetch, setGeneratedFetch } from './lib/api/client'
  import {
    addAttachment,
    addLabel as addLabelRequest,
    assignIssue,
    captureTelemetryEvent,
    claimIssue as claimIssueRequest,
    closeIssue as closeIssueRequest,
    createComment,
    createIssue as createIssueRequest,
    createLink,
    createRecurrence as createRecurrenceRequest,
    deleteRecurrence as deleteRecurrenceRequest,
    editIssue as editIssueRequest,
    getInitProjectUrl,
    getListUIFoldersUrl,
    initProject,
    importIssues,
    importGitHubProject,
    health,
    listTokens,
    moveIssue as moveIssueRequest,
    notifyIssue,
    patchIssueMetadata,
    patchProjectMetadata,
    patchRecurrence as patchRecurrenceRequest,
    readUIReferences,
    resolveUIIssueReference,
    removeLabel as removeLabelRequest,
    reopenIssue as reopenIssueRequest,
    setIssuePriority,
    unassignIssue,
    type CreateRecurrenceRequestBody,
    type initProjectResponse,
    type listUIFoldersResponse,
    type PatchRecurrenceRequestBody,
    type ProjectOut,
    type RecurrenceTemplateInput,
    type RecurrenceTemplateUpdateInput,
    type UIFoldersResponseBody,
    type UIIssueReference,
    type UIReferencesResponseBody,
    type TokenOut,
  } from './lib/api/generated'
  import {
    createDaemonFetch,
    fetchWebDaemons,
    rosterUnavailable,
    type WebDaemonInfo,
    type WebDaemonRoster,
  } from './lib/daemons/client'
  import {
    loadDaemonRoute,
    loadDaemonSelection,
    saveDaemonRoute,
    saveDaemonSelection,
  } from './lib/daemons/state'
  import {
    AuthenticationRequiredError,
    clearSessionCredentials,
    consumeLaunchFragment,
    exchangeLoginToken,
    isAuthenticationRequiredError,
    loadSessionCredentials,
    openLocalSession,
    openTrustedProxySession,
    selectAuthenticationMode,
    type AuthenticationMode,
    type LaunchState,
  } from './lib/auth/session'
  import {
    EventStreamController,
    InvalidationController,
    RefreshScheduler,
  } from './lib/events/controller'
  import { openEventStream } from './lib/events/sse'
  import { parseRoute, serializeRoute, screenNameForRoute, type KataRoute } from './lib/router'
  import type {
    KataCreateRecurrenceInput,
    KataPatchRecurrenceInput,
    KataRecurrence,
    KataTaskCloseRequest,
    KataTaskCloseResult,
    KataTaskEditPatch,
  } from './lib/kata/types'
  import {
    MutationController,
    type MutationContext,
    type MutationResult,
    type MutationState,
  } from './lib/mutations/controller'
  import {
    collectionIntentKey,
    createUISnapshotRequest,
    projectUISnapshot,
    keepsEditingEnabled,
    SnapshotController,
    isOpenSubview,
    reuseOpenSnapshotIntent,
    snapshotIntentForRoute,
    snapshotRequestIntent,
    uiSnapshotIntentKey,
    withSelectedTask,
    type SnapshotState,
    type UISnapshot,
    type UISnapshotIntent,
  } from './lib/state/snapshot'
  import { preferenceSetting, type Preferences } from './lib/state/preferences'
  import { themeOptions } from './lib/state/theme'
  import { applicationRoutePath, currentApplicationBaseURL } from './lib/applicationBase'
  import { startSessionEndedReporting } from './lib/session-ended'

  type ShellMode = 'loading' | 'launch' | 'login' | 'route-error' | 'ready'
  type AppRoute = Exclude<KataRoute, { kind: 'route-error' }>
  const requestActor = webActor
  const routePath = applicationRoutePath()
  const mountedApplication = currentApplicationBaseURL().pathname !== '/'

  initTheme(themeOptions)

  if (window.location.pathname === '/') {
    history.replaceState(null, '', `/kata${window.location.search}${window.location.hash}`)
  }
  const launch = consumeLaunchFragment(window.location, history.replaceState.bind(history))
  if (launch.daemonID) saveDaemonSelection(launch.daemonID)
  const launchDaemonID = launch.daemonID ?? loadDaemonSelection()
  const directDaemonTarget = launch.directTarget === true || mountedApplication
  const selectedAuthentication = selectAuthenticationMode(launch)
  const initialRoute = parseRoute(new URL(window.location.href))
  let route = $state(initialRoute)
  let linkUpgradeRequired = false
  let acceptedRoute = $state<AppRoute | undefined>()
  let preview = $state.raw<{ snapshot: UISnapshot; route: AppRoute } | undefined>()
  let returnPath = $state(launch.returnPath)
  let mode = $state(initialMode(launch, initialRoute, selectedAuthentication))
  let authority = $state.raw<SnapshotState<UISnapshotIntent, UISnapshot> | undefined>()
  // The list route last shown from the snapshot already loaded, without a
  // request of its own.
  let listFromLoadedSnapshot = $state.raw<AppRoute | undefined>()
  let shownSnapshot:
    | { source: UISnapshot; projectUID: string | undefined; listOnly: boolean; value: UISnapshot }
    | undefined
  const sourceRows = $derived(authority?.snapshot?.collection)
  const sourceLinks = $derived(authority?.snapshot?.collection_links)
  const projectUID = $derived(acceptedRoute?.projectUID)
  const projectList = $derived(
    projectUID && sourceRows && sourceLinks
      ? projectUISnapshot({ collection: sourceRows, collection_links: sourceLinks }, projectUID)
      : undefined,
  )
  // The daemon sends every project's tasks; the shell shows the accepted route's
  // share of them. The same inputs keep the same object, so an unchanged
  // revalidation does not re-render the list.
  const shellSnapshot = $derived.by(() => {
    const source = authority?.snapshot ?? preview?.snapshot
    if (!source) return undefined
    // A list shown from a task's snapshot leaves that task's detail behind.
    const listOnly = acceptedRoute !== undefined && acceptedRoute === listFromLoadedSnapshot
    if (
      shownSnapshot?.source === source &&
      shownSnapshot.projectUID === projectUID &&
      shownSnapshot.listOnly === listOnly
    ) {
      return shownSnapshot.value
    }
    let value = projectList ? { ...source, ...projectList } : source
    if (listOnly && (value.selected || value.graph)) {
      value = { ...value }
      delete value.selected
      delete value.graph
    }
    shownSnapshot = { source, projectUID, listOnly, value }
    return value
  })
  let references = $state<UIReferencesResponseBody | undefined>()
  const ownerOptions = $derived(
    (references?.owners ?? []).map((owner) => ({ name: owner, label: owner })),
  )
  let mutationPending = $state(false)
  let issued = $state<
    { daemonID: string | undefined; account: string | undefined; plaintext: string } | undefined
  >()
  $effect(() => {
    if (
      issued &&
      (issued.daemonID !== activeDaemonID ||
        (mode === 'ready' &&
          authority?.snapshot &&
          !authority.loading &&
          !authority.stale &&
          !authority.authenticationRequired &&
          issued.account !== authority.snapshot.capabilities.account))
    )
      issued = undefined
  })
  let mutationState = $state<MutationState>({ kind: 'idle' })
  let draftFenceGeneration = $state(0)
  let pendingCreate:
    | { title: string; parentIssueUID?: string; projectUID: string; key: string }
    | undefined
  let pendingComment: { identity: string; key: string } | undefined
  let automaticSessionAttempted: 'loopback' | 'proxy' | undefined
  let advertisedAuthentication = $state<
    'loopback' | 'login' | 'proxy' | 'unavailable' | undefined
  >()
  let localSignInRefused = $state(false)
  const launchHelp = $derived(
    advertisedAuthentication === 'proxy' ||
      (advertisedAuthentication === 'loopback' && !localSignInRefused)
      ? 'retry'
      : advertisedAuthentication === 'loopback'
        ? 'host'
        : 'unavailable',
  )
  const setting = preferenceSetting()
  const preferences = $derived(setting.value)
  // How many closed issues the board's Closed column has loaded from the server.
  let boardClosedLimit = defaultDoneLimit
  let logbookLimit: number | 'all' = logbookPageSize
  let versionMismatch = $state(false)
  let liveUpdatesReconnecting = $state(false)
  let daemonInfos = $state<WebDaemonInfo[]>([])
  let repositoryLinkingAllowed = $state(false)
  let activeDaemonID = $state<string | undefined>()
  let explicitDaemonID = launchDaemonID
  let daemonRosterLoaded = false
  let daemonRosterAbort: AbortController | undefined
  let daemonRefreshAbort: AbortController | undefined
  let directLinkingAbort: AbortController | undefined
  let authenticationRecoveryPending = false
  let authenticationRecoveryCompletion: Promise<boolean> | undefined
  let daemonSwitching = $state(false)
  let daemonError = $state<string | undefined>()
  let referenceAbort: AbortController | undefined
  let referenceGeneration = 0
  let credentialTokens = $state<TokenOut[]>([])
  let syncRefreshGeneration = $state(0)
  let credentialLoading = $state(false)
  let credentialError = $state<string | undefined>()
  let credentialAbort: AbortController | undefined
  let credentialGeneration = 0
  let destroyed = false
  const observedFetch: typeof fetch = async (input, init) => {
    const response = await fetch(input, init)
    const authentication = response.headers.get('X-Kata-Web-Authentication')
    if (
      authentication === 'loopback' ||
      authentication === 'login' ||
      authentication === 'proxy' ||
      authentication === 'unavailable'
    ) {
      advertisedAuthentication = authentication
    }
    return response
  }
  const daemonFetch = createDaemonFetch(() => activeDaemonID, observedFetch)
  const browserFetch = createCredentialedFetch(
    undefined,
    daemonFetch,
    rejectCredentialsAndRequireAuthentication,
  )
  // Reads the direct target's own roster permission. A 401 here leaves linking
  // unavailable instead of starting an authentication transition.
  const directPermissionFetch = createCredentialedFetch(undefined, fetch)
  // Bypasses the daemon switcher, but still reads how the page signs in, so a
  // first 401 here after Kata restarts recovers the session.
  const searchSettingsPostFetch = createCredentialedFetch(
    undefined,
    observedFetch,
    rejectCredentialsAndRequireAuthentication,
  )
  setGeneratedFetch(browserFetch)
  // A host app that drives the theme, such as the Kenn app, already has this tab.
  const inHostTab = '__KIT_UI_HOST_THEME_CHOICE__' in globalThis
  let browserTelemetry: ReturnType<typeof startBrowserTelemetry> | undefined
  let stopQuietSubscription: (() => void) | undefined
  let sessionEnded: ReturnType<typeof startSessionEndedReporting> | undefined
  // Only a signed-in tab counts as an opening; anonymous viewers send nothing.
  function reportAppOpened(): void {
    if (destroyed || loadSessionCredentials() === undefined) return
    sessionEnded ??= startSessionEndedReporting(async (duration) => {
      browserTelemetry?.reportVisit(
        { event: 'session_ended', properties: { surface: 'web', duration_bucket: duration } },
        { keepalive: true },
      )
    }, true)
    if (browserTelemetry) {
      sessionEnded.resume()
      return
    }
    browserTelemetry = startBrowserTelemetry({
      route: '/api/v1/ui/telemetry',
      surface: 'web',
      storageKey: 'kata.web.app-opened.v1',
      post: async (_route, event, options) => {
        const response = await captureTelemetryEvent(event, options)
        if (response.status === 401) {
          restartAppOpenedAfterAuthentication()
          throw new Error('Telemetry authentication expired')
        }
        return response
      },
    })
    stopQuietSubscription = browserTelemetry.onQuietChange((quiet) => sessionEnded?.setQuiet(quiet))
    sessionEnded.resume()
    reportScreenViewed()
  }
  function restartAppOpenedAfterAuthentication(): void {
    sessionEnded?.pause()
    stopQuietSubscription?.()
    browserTelemetry?.stop()
    browserTelemetry = undefined
    reportAppOpened()
  }
  function reportPromo(event: 'beta_notice_shown' | 'beta_notice_clicked'): void {
    browserTelemetry?.reportVisit({ event, properties: {} })
  }
  function reportScreenViewed(): void {
    if (destroyed || mode !== 'ready' || !acceptedRoute || !loadSessionCredentials()) return
    const screen = screenNameForRoute(acceptedRoute)
    if (screen) browserTelemetry?.reportScreen(screen)
  }
  $effect(() => {
    reportScreenViewed()
  })
  const requestSnapshot = createUISnapshotRequest()
  const snapshots = new SnapshotController(
    requestSnapshot,
    uiSnapshotIntentKey,
    keepsEditingEnabled,
  )
  const mutationAuthority = () => ({
    canMutate: authority?.canMutate ?? false,
    actorPolicy: authority?.snapshot?.capabilities.actor_policy ?? 'readonly',
  })
  const mutations = new MutationController({
    authority: mutationAuthority,
    refresh: refreshMutationAuthority,
    onAuthenticationRequired: requireAuthentication,
  })
  const accessMutations = new MutationController({
    authority: () => ({
      canMutate: canAdministerAccess(),
      actorPolicy: authority?.snapshot?.capabilities.actor_policy ?? 'readonly',
    }),
    refresh: async () => {
      await refreshSnapshot(true)
      return canAdministerAccess()
    },
    onAuthenticationRequired: requireAuthentication,
  })

  function canAdministerAccess(): boolean {
    return authority?.snapshot?.capabilities.access_admin === true && canAdministerDaemon()
  }

  function canAdministerDaemon(): boolean {
    const expiresAt = authority?.snapshot?.capabilities.expires_at
    return (
      authority?.snapshot !== undefined &&
      !authority.stale &&
      !authority.loading &&
      !authority.authenticationRequired &&
      !daemonSwitching &&
      !daemonError &&
      !liveUpdatesReconnecting &&
      (!expiresAt || Date.parse(expiresAt) > Date.now()) &&
      (!activeDaemonID ||
        daemonInfos.find((daemon) => daemon.id === activeDaemonID)?.local === true)
    )
  }

  // The page's own daemon stays selected while its authority refreshes or
  // reconnects; canAdministerDaemon gates saves.
  function daemonSettingsSelected(): boolean {
    return (
      authority?.snapshot !== undefined &&
      !authority.authenticationRequired &&
      (!activeDaemonID ||
        daemonInfos.find((daemon) => daemon.id === activeDaemonID)?.local === true)
    )
  }

  // A new default time zone moves planning dates.
  function daemonSettingsChanged(): void {
    invalidations.refreshAll()
  }

  let recurrenceRevision = $state(0)
  const invalidations = new InvalidationController((full) => refreshSnapshot(full))
  const stream = new EventStreamController({
    connect: (cursor, signal, onOpen) => openEventStream(browserFetch, cursor, signal, onOpen),
    onFrame: (frame) => {
      if (frame.event.startsWith('recurrence.')) recurrenceRevision++
      invalidations.frame(frame)
    },
    onAuthenticationRequired: requireAuthentication,
    onState: (state) => {
      if (state === 'connecting' || (state === 'stopped' && document.hidden)) return
      const reconnect = state === 'reconnecting' || (state === 'online' && liveUpdatesReconnecting)
      liveUpdatesReconnecting = state === 'reconnecting'
      if (reconnect) invalidations.reconnect()
      else if (state === 'online') invalidations.refresh()
    },
  })
  const scheduler = new RefreshScheduler({
    refresh: () => invalidations.refresh(),
    openEvents: () => {
      if (authority?.snapshot) stream.start(authority.cursor)
      return () => stream.stop()
    },
    wallClockSensitive: () =>
      route.kind !== 'route-error' && route.filters.status.includes('ready'),
  })
  function reportOutcome(event: 'search_empty' | 'error_shown', kind?: string): void {
    if (!loadSessionCredentials()) return
    browserTelemetry?.reportVisit({
      event,
      properties: { surface: 'web', ...(kind ? { kind } : {}) },
    })
  }
  const unsubscribe = snapshots.subscribe((state) => {
    authority = { ...state }
    if (preview && (state.snapshot || !state.loading)) {
      preview = undefined
      if (!state.snapshot) mode = 'loading'
    }
    if (
      state.snapshot &&
      !state.loading &&
      !state.authenticationRequired &&
      route.kind !== 'route-error' &&
      (!route.link || route.issueUID !== undefined)
    ) {
      mode = 'ready'
    }
  })

  $effect(() => {
    setThemeMode(preferences.theme)
  })

  $effect(() => {
    if (
      route.kind === 'kata' &&
      route.view === 'settings' &&
      route.section === 'access' &&
      authority?.snapshot &&
      authority.snapshot.capabilities.token_audit_read !== true &&
      authority.snapshot.capabilities.access_admin !== true &&
      !authority.loading &&
      !authority.stale &&
      !authority.authenticationRequired &&
      !daemonSwitching &&
      !daemonError
    ) {
      fenceCredentialAudit()
      route = { ...route, view: 'settings', section: 'appearance' }
      history.replaceState(null, '', serializeRoute(route))
      if (activeDaemonID) saveDaemonRoute(activeDaemonID, serializeRoute(route))
      loadRoute()
    }
  })

  $effect(() => {
    if (versionMismatch || mode === 'loading' || route.kind === 'route-error' || !shellSnapshot) {
      document.title = 'Kata'
    }
  })

  onMount(() => {
    const visibility = () => {
      scheduler.visibilityChanged(!document.hidden)
      if (!document.hidden) {
        syncRefreshGeneration++
        if (!credentialLoading) void refreshCredentials()
      }
    }
    const focus = () => {
      scheduler.focused()
    }
    const environment = () => scheduler.environmentChanged()
    const showVersionMismatch = () => {
      versionMismatch = true
    }
    const popstate = () => {
      logbookLimit = logbookPageSize
      const next = parseRoute(new URL(window.location.href))
      const current = route.kind === 'kata' ? route : undefined
      if (current?.view === 'settings' && current.section === 'access') fenceCredentialAudit()
      route = next
      if (next.kind === 'route-error') {
        mode = 'route-error'
        return
      }
      mode = (authority?.snapshot || preview) && !next.link ? 'ready' : 'loading'
      if (!keepsOpeningList(current, next)) loadRoute()
    }
    // A tab opened in the background has no change event to report that it is hidden.
    scheduler.visibilityChanged(!document.hidden)
    document.addEventListener('visibilitychange', visibility)
    window.addEventListener('focus', focus)
    window.addEventListener('pageshow', environment)
    window.addEventListener('popstate', popstate)
    window.addEventListener('kata:versionMismatch', showVersionMismatch)
    const credentialRefreshTimer = window.setInterval(() => {
      if (!document.hidden) {
        syncRefreshGeneration++
        if (!credentialLoading) void refreshCredentials()
      }
    }, 30_000)
    reportAppOpened()
    if (route.kind !== 'route-error' && launch.kind !== 'login') {
      if (loadSessionCredentials() !== undefined) {
        void startAuthority()
      } else if (selectedAuthentication === undefined) {
        void startAutomaticSession(launch.returnPath, 'loopback')
      }
    }
    return () => {
      destroyed = true
      document.removeEventListener('visibilitychange', visibility)
      window.removeEventListener('focus', focus)
      window.removeEventListener('pageshow', environment)
      window.removeEventListener('popstate', popstate)
      window.removeEventListener('kata:versionMismatch', showVersionMismatch)
      window.clearInterval(credentialRefreshTimer)
      stopQuietSubscription?.()
      browserTelemetry?.stop()
      sessionEnded?.stop()
      scheduler.stop()
      invalidations.stop()
      snapshots.abort()
      daemonRosterAbort?.abort()
      daemonRefreshAbort?.abort()
      directLinkingAbort?.abort()
      referenceGeneration += 1
      referenceAbort?.abort()
      fenceCredentialAudit()
      unsubscribe()
      cleanupTheme()
    }
  })

  async function login(token: string, requestedPath: string): Promise<void> {
    const session = await exchangeLoginToken(token, requestedPath)
    // What is loaded may be another account's; show nothing until this sign-in's
    // own data arrives.
    clearLoadedData()
    invalidateDaemonRoster()
    await navigateAfterAuthentication(session.returnPath)
  }

  function invalidateDaemonRoster(): void {
    daemonRosterAbort?.abort()
    daemonRefreshAbort?.abort()
    directLinkingAbort?.abort()
    if (!directDaemonTarget) daemonRosterLoaded = false
  }

  function clearLoadedData(): void {
    snapshots.clear()
    referenceGeneration += 1
    referenceAbort?.abort()
    references = undefined
    acceptedRoute = undefined
  }

  async function navigateAfterAuthentication(target: string): Promise<boolean> {
    reportAppOpened()
    const parsed = new URL(target, window.location.origin)
    const canonicalTarget =
      parsed.pathname === '/'
        ? `${routePath}${parsed.search}`
        : `${parsed.pathname}${parsed.search}`
    history.replaceState(null, '', canonicalTarget)
    logbookLimit = logbookPageSize
    route = parseRoute(new URL(window.location.href))
    mode = route.kind === 'route-error' ? 'route-error' : authority?.snapshot ? 'ready' : 'loading'
    return route.kind !== 'route-error' && (await startAuthority())
  }

  function search(reference: string): void {
    navigate({
      kind: 'kata',
      view: 'all-open',
      graph: false,
      filters: { status: ['all'], owner: [], label: [], relationship: [], text: reference },
    })
  }

  function navigate(next: AppRoute): void {
    const current = route.kind === 'kata' ? route : undefined
    if (
      next.link &&
      (!next.issueUID ||
        next.issueUID !== current?.issueUID ||
        next.projectUID !== current?.projectUID)
    ) {
      next = { ...next }
      delete next.link
    }
    if (
      route.kind !== 'route-error' &&
      route.view === 'settings' &&
      route.section === 'access' &&
      (next.view !== 'settings' || next.section !== 'access')
    ) {
      fenceCredentialAudit()
    }
    history.pushState(null, '', serializeRoute(next))
    if (
      route.kind === 'route-error' ||
      route.projectUID !== next.projectUID ||
      route.board !== next.board ||
      serializeFilters(route) !== serializeFilters(next)
    ) {
      boardClosedLimit = defaultDoneLimit
      logbookLimit = logbookPageSize
    }
    if (next.view !== 'logbook') logbookLimit = logbookPageSize
    route = next
    if (activeDaemonID) saveDaemonRoute(activeDaemonID, serializeRoute(next))
    mode = authority?.snapshot || preview ? 'ready' : 'loading'
    if (!keepsOpeningList(current, next)) loadRoute()
  }

  function keepsOpeningList(current: AppRoute | undefined, next: AppRoute): boolean {
    return (
      preview !== undefined &&
      current !== undefined &&
      !next.link &&
      uiSnapshotIntentKey(requestIntentForRoute(current)) ===
        uiSnapshotIntentKey(requestIntentForRoute(next))
    )
  }

  // Shows a list the accepted snapshot already holds, such as another project,
  // in the same frame. Live updates keep that snapshot current; a polled daemon
  // is asked again in the background. Any other route waits for its snapshot.
  function loadRoute(): void {
    // The $state proxy of the route, which refreshSnapshot accepts again after
    // a revalidation. Accepting the same object keeps shellSnapshot, so an
    // unchanged revalidation does not normalize and render the list again.
    const next = route
    if (next.kind === 'route-error') return
    if (!showsFromAcceptedSnapshot(next)) {
      void startAuthority()
      return
    }
    // Skip warm switches both into and out of Delegated or Today within a
    // project; project changes, the poll timer, and focus still refresh.
    const switchingOpenView =
      snapshots.state.intent?.view === 'all-open' &&
      !next.board &&
      acceptedRoute?.projectUID === next.projectUID &&
      acceptedRoute?.view !== next.view &&
      (isOpenSubview(next.view) || isOpenSubview(acceptedRoute?.view))
    acceptedRoute = next
    listFromLoadedSnapshot = next
    mode = 'ready'
    if (!switchingOpenView && authority?.snapshot?.capabilities.updates === 'poll')
      invalidations.refresh()
  }

  function showsFromAcceptedSnapshot(next: AppRoute): boolean {
    const accepted = usableAcceptedIntent()
    return (
      next.issueUID === undefined &&
      !next.link &&
      !isDaemonView(next.view) &&
      accepted !== undefined &&
      collectionIntentKey(accepted) === collectionIntentKey(requestIntentForRoute(next, accepted))
    )
  }

  function usableAcceptedIntent(): UISnapshotIntent | undefined {
    const accepted = snapshots.state
    return accepted.snapshot !== undefined &&
      !accepted.loading &&
      !accepted.stale &&
      !accepted.authenticationRequired &&
      !daemonSwitching &&
      daemonError === undefined
      ? accepted.intent
      : undefined
  }

  // Reads the route afresh after an await; TypeScript would keep a narrowing
  // of the route variable from before it.
  function currentRoute(): KataRoute {
    return route
  }

  function requestIntentForRoute(next: AppRoute, loaded?: UISnapshotIntent): UISnapshotIntent {
    const intent = snapshotRequestIntent(
      snapshotIntentForRoute(next, undefined, undefined, {
        closedLimit: boardClosedLimit,
        logbookLimit,
      }),
    )
    const request = activeDaemonID ? { ...intent, daemonID: activeDaemonID } : intent
    return reuseOpenSnapshotIntent(request, loaded)
  }

  async function createProject(name: string, makeInbox = false): Promise<KataCreatedProject> {
    let changed = false
    let project: KataCreatedProject['project']
    const accepted = await runMutation({}, async (context) => {
      const result = await initProject(context.body({ name }, requestActor))
      if (result.status !== 200) return result
      changed = result.data.created
      if (!makeInbox) return result
      project = { id: result.data.project.id, uid: result.data.project.uid }
      return patchInboxProject(result.data.project, context)
    })
    if (!accepted) {
      if (changed && mutationState.kind === 'domain-error') await refreshSnapshot(true)
      throw new Error(mutationMessage(mutationState) ?? 'Could not create project.')
    }
    return { changed, ...(project ? { project } : {}) }
  }

  async function createGettingStarted(): Promise<void> {
    await runMutation({}, async (context) => {
      const project = await initProject(context.body({ name: 'Getting started' }, requestActor))
      if (project.status !== 200) return project
      const timestamp = project.data.project.created_at
      return importIssues(
        { projectId: project.data.project.id },
        context.body(
          {
            actor: requestActor,
            source: 'kata-web-getting-started',
            items: [
              {
                external_id: 'move-to-today',
                title: 'Move a task to Today',
                body: "Open this task, choose Scheduled in its properties, and pick today's date. It will appear under Today.",
                author: requestActor,
                status: 'open',
                created_at: timestamp,
                updated_at: timestamp,
              },
              {
                external_id: 'hand-to-agent',
                title: 'Hand a task to your coding agent',
                body: "With a coding agent that works with Kata installed, give it this task's ID from the header and ask it to work on the task. Once it claims the task, Owner shows who has it.",
                author: requestActor,
                status: 'open',
                created_at: timestamp,
                updated_at: timestamp,
              },
            ],
          },
          requestActor,
        ),
      )
    })
  }

  async function importGitHubIssues(repository: string): Promise<void> {
    const result = await mutations.execute({}, (context) =>
      importGitHubProject(context.body({ repository }, requestActor)),
    )
    if (result === false)
      throw new Error(
        actionFailure(
          (detail) => detail.includes('no GitHub credentials for '),
          'Install GitHub CLI and run gh auth login on the computer that runs Kata, then try again. If you just installed GitHub CLI and it still fails, restart Kata.',
          'Could not import GitHub issues.',
          mutations.state,
        ),
      )
  }

  async function listFolders(path?: string): Promise<UIFoldersResponseBody> {
    const result = await orvalFetch<listUIFoldersResponse>(
      getListUIFoldersUrl(path === undefined ? undefined : { path }),
      { method: 'GET' },
      searchSettingsPostFetch,
    )
    if (result.status !== 200)
      throw new Error(result.data?.error?.message || "Can't open this folder.")
    return result.data
  }

  // The daemon switcher refuses folder paths, so linking goes to the page's
  // own daemon; the button is offered only when that daemon is the active one.
  async function linkRepository(
    path: string,
    name?: string,
  ): Promise<{ projectUID: string; warning?: string }> {
    let linked: ProjectOut | undefined
    let warning: string | undefined
    const accepted = await runMutation({}, async (context) => {
      const body = context.body({ start_path: path, ...(name ? { name } : {}) }, requestActor)
      const result = await orvalFetch<initProjectResponse>(
        getInitProjectUrl(),
        {
          method: 'POST',
          headers: { ...Object.fromEntries(context.headers), 'Content-Type': 'application/json' },
          body: JSON.stringify(body),
        },
        searchSettingsPostFetch,
      )
      if (result.status === 200) {
        linked = result.data.project
        warning = result.data.warning || undefined
      }
      return result
    })
    if (!accepted || !linked) {
      throw new Error(
        actionFailure(
          (detail) => detail === 'cannot derive project name outside a workspace',
          'Pick a Git repository, or type a project name.',
          'Could not link this repository.',
        ),
      )
    }
    return { projectUID: linked.uid, ...(warning ? { warning } : {}) }
  }
  function patchInboxProject(project: ProjectOut, context: MutationContext) {
    context.headers.set('If-Match', `"rev-${project.revision}"`)
    return patchProjectMetadata(
      { projectId: project.id },
      { actor: requestActor, patch: { role: 'inbox' } },
      { headers: context.headers },
    )
  }

  function takeDuplicateCandidates() {
    if (mutationState.kind !== 'domain-error' || mutationState.code !== 'duplicate_candidates')
      return
    const { detail, data } = mutationState
    const candidates = data?.candidates as MatchingTask[]
    takeMutationState()
    return { detail, candidates }
  }

  async function createIssue(
    title: string,
    parent?: { projectID: number; projectUID: string; issueUID: string },
    target?: string | { id: number; uid: string },
    forceNew?: boolean,
  ): Promise<void> {
    const project = parent
      ? authority?.snapshot?.catalog?.find(({ project }) => project.id === parent.projectID)
          ?.project
      : typeof target === 'object'
        ? target
        : authority?.snapshot?.catalog?.find(({ project }) =>
            target ? project.uid === target : project.metadata?.role === 'inbox',
          )?.project
    if (!project) throw new Error('Task project is not available.')

    const create =
      pendingCreate?.title === title &&
      pendingCreate.parentIssueUID === parent?.issueUID &&
      pendingCreate.projectUID === project.uid
        ? pendingCreate
        : {
            title,
            projectUID: project.uid,
            ...(parent ? { parentIssueUID: parent.issueUID } : {}),
            key: createULID(),
          }
    pendingCreate = create
    const options = { draft: title, createKey: create.key, actionKind: 'issue_created' }
    const accepted = await runMutation(options, (context) =>
      createIssueRequest(
        { projectId: String(project.id) },
        context.body(
          {
            title,
            ...(forceNew ? { force_new: true } : {}),
            ...(parent
              ? {
                  links: [
                    {
                      type: 'parent' as const,
                      to_ref: parent.issueUID,
                      to_project_uid: parent.projectUID,
                    },
                  ],
                }
              : {}),
          },
          requestActor,
        ),
        { headers: { 'Idempotency-Key': create.key, 'X-Kata-Surface': 'web' } },
      ),
    )
    if (!accepted) {
      const duplicate = takeDuplicateCandidates()
      if (duplicate)
        throw Object.assign(new Error(duplicate.detail), { candidates: duplicate.candidates })
      throw new Error(mutationMessage(mutationState) ?? 'Could not create task.')
    }
    pendingCreate = undefined
  }

  async function loadReferences(): Promise<void> {
    if (destroyed) return
    const generation = referenceGeneration
    referenceAbort?.abort()
    const abort = new AbortController()
    referenceAbort = abort
    const daemonID = activeDaemonID
    try {
      const result = await readUIReferences({ limit: 200 }, { signal: abort.signal })
      if (
        result.status === 200 &&
        !destroyed &&
        !abort.signal.aborted &&
        generation === referenceGeneration &&
        daemonID === activeDaemonID
      ) {
        references = result.data
      }
    } catch {
      // Snapshot authority remains usable when reference enrichment is canceled or unavailable.
    } finally {
      if (referenceAbort === abort) referenceAbort = undefined
    }
  }

  async function searchReferences(query: string, projectUID?: string): Promise<UIIssueReference[]> {
    const generation = referenceGeneration
    const daemonID = activeDaemonID
    const stale = () =>
      destroyed || generation !== referenceGeneration || daemonID !== activeDaemonID
    if (projectUID) return searchTaskReferences(query, stale, projectUID)
    const result = await readUIReferences({ q: query, limit: 20 })
    if (stale()) return []
    return result.status === 200 ? (result.data.issues ?? []) : []
  }

  async function editIssue(uid: string, patch: KataTaskEditPatch): Promise<boolean> {
    const target = selectedMutationTarget(uid)
    if (!target) return false
    const related = patch.links_delta?.add_related?.[0]
    if (related) {
      return runTaskMutation({ draft: patch }, (context) =>
        createLink(
          { projectId: target.project_id, ref: target.ref },
          context.body({ type: 'related' as const, to_ref: related }, requestActor),
        ),
      )
    }
    const body: { title?: string; body?: string; expected_content_revision?: number } = {}
    if (patch.title !== undefined) body.title = patch.title
    if (patch.body !== undefined) body.body = patch.body
    if (patch.expected_content_revision !== undefined)
      body.expected_content_revision = patch.expected_content_revision
    return runTaskMutation({ draft: patch }, (context) =>
      editIssueRequest(
        { projectId: String(target.project_id), ref: target.ref },
        context.body(body, requestActor),
      ),
    )
  }

  async function patchMetadata(uid: string, patch: Record<string, unknown>): Promise<boolean> {
    const target = selectedMutationTarget(uid)
    const revision = selectedRevision(uid)
    if (!target || !revision) return false
    return runTaskMutation({ draft: patch, revision }, (context) =>
      patchIssueMetadata(
        { projectId: target.project_id, ref: target.ref },
        context.body({ patch }, requestActor),
        { headers: context.headers },
      ),
    )
  }

  async function attachFile(uid: string, file: File): Promise<void> {
    const target = selectedMutationTarget(uid)
    if (!target) throw new Error('issue_not_found')
    let failure: string | undefined
    const accepted = await runTaskMutation({ draft: file }, async (context) => {
      const result = await addAttachment(
        { projectId: target.project_id, ref: target.ref },
        file,
        { name: file.name, ...context.body<{ actor?: string }>({}, requestActor) },
        { headers: context.headers },
      )
      failure = attachmentFailure(result.data)
      return result
    })
    if (!accepted) throw new Error(attachmentError(failure))
  }

  // A missing Docbank is a known failure that Attachments names, so it doesn't
  // leave the banner calling the write uncertain.
  function attachmentError(failure: string | undefined): string {
    if (failure) takeMutationState()
    return failure ?? mutationMessage(mutationState) ?? 'attachment_upload_failed'
  }

  // A missing Docbank comes back as 503, which the mutation state reports as
  // uncertain; keep its code and next step for the task's Attachments section.
  function attachmentFailure(body: unknown): string | undefined {
    const error = (body as { error?: { code?: unknown; hint?: unknown } } | undefined)?.error
    if (error?.code !== 'docbank_not_configured' && error?.code !== 'docbank_hub_not_configured')
      return undefined
    return typeof error.hint === 'string' && error.hint
      ? `${error.code}: ${error.hint}`
      : error.code
  }

  async function addComment(
    uid: string,
    body: string,
    reply?: KataCommentReplyIntent,
  ): Promise<boolean> {
    const target = selectedMutationTarget(uid)
    if (!target) return false
    const identity = commentRetryIdentity(uid, body, reply)
    const comment =
      pendingComment?.identity === identity ? pendingComment : { identity, key: createULID() }
    pendingComment = comment
    const accepted = await runTaskMutation({ draft: body }, (context) =>
      createComment(
        { projectId: String(target.project_id), ref: target.ref },
        context.body(
          {
            body,
            ...(reply ? { reply_to: reply.replyTo, kind: reply.kind, force: reply.force } : {}),
          },
          requestActor,
        ),
        { headers: { 'Idempotency-Key': comment.key } },
      ),
    )
    if (accepted) pendingComment = undefined
    return accepted
  }

  async function createRecurrence(
    projectID: number,
    input: KataCreateRecurrenceInput,
  ): Promise<void> {
    const issue = selectedIssue()
    const issueZone =
      issue?.project_id === projectID && issue.short_id === input.initialIssueRef
        ? issue.metadata?.timezone
        : undefined
    const body: CreateRecurrenceRequestBody = {
      initial_issue_ref: input.initialIssueRef,
      rrule: input.rrule,
      dtstart: input.dtstart,
      timezone:
        input.timezone ??
        (typeof issueZone === 'string' && issueZone.trim()
          ? issueZone.trim()
          : await resolveRecurrenceTimezone(input.fallbackTimezone)),
      template: recurrenceTemplate(input.template),
    }
    const accepted = await runMutation({ draft: input }, (context) =>
      createRecurrenceRequest(
        { projectId: projectID },
        context.body(body, input.actor || requestActor),
      ),
    )
    if (!accepted) throw new Error(mutationMessage(mutationState) ?? 'Could not create recurrence.')
    recurrenceRevision++
  }

  async function patchRecurrence(
    recurrence: KataRecurrence,
    input: KataPatchRecurrenceInput,
    etag: string,
  ): Promise<void> {
    const body: PatchRecurrenceRequestBody = {}
    if (input.rrule !== undefined) body.rrule = input.rrule
    if (input.dtstart !== undefined) body.dtstart = input.dtstart
    if (input.timezone !== undefined) body.timezone = input.timezone
    if (input.fallbackTimezone !== undefined)
      body.timezone = await resolveRecurrenceTimezone(input.fallbackTimezone)
    if (input.template !== undefined) body.template = recurrenceTemplateUpdate(input.template)
    const accepted = await runMutation({ draft: input, revision: etag }, (context) =>
      patchRecurrenceRequest(
        { projectId: recurrence.project_id, recurrenceUid: recurrence.uid },
        context.body(body, input.actor || requestActor),
        { headers: context.headers },
      ),
    )
    if (accepted) {
      recurrenceRevision++
      return
    }
    if (mutationState.kind === 'revision-conflict') {
      throw Object.assign(new Error(mutationState.detail), {
        status: 412,
        code: mutationState.code,
      })
    }
    throw new Error(mutationMessage(mutationState) ?? 'Could not update recurrence.')
  }

  async function resolveRecurrenceTimezone(localZone?: string): Promise<string> {
    const daemonID = activeDaemonID
    const response = await health()
    if (daemonID !== activeDaemonID) throw new Error('Daemon changed while saving.')
    if (response.status !== 200) throw new Error('Could not load the daemon timezone.')
    const zone = response.data.default_timezone
    return zone && zone !== 'Local' ? zone : localZone || 'UTC'
  }

  async function deleteRecurrence(recurrence: KataRecurrence): Promise<void> {
    const accepted = await runMutation(
      { draft: recurrence, revision: `"rev-${recurrence.revision}"` },
      async (context) => {
        const result = await deleteRecurrenceRequest(
          { projectId: recurrence.project_id, recurrenceUid: recurrence.uid },
          authority?.snapshot?.capabilities.actor_policy === 'identity'
            ? undefined
            : { actor: requestActor },
          { headers: context.headers },
        )
        return { ...result, data: result.status === 204 ? true : result.data }
      },
    )
    if (!accepted) {
      if (mutationState.kind === 'revision-conflict') {
        throw Object.assign(new Error(mutationState.detail), { status: 412 })
      }
      throw new Error(mutationMessage(mutationState) ?? 'Could not stop repeating.')
    }
    recurrenceRevision++
  }

  function recurrenceTemplate(
    input: KataCreateRecurrenceInput['template'],
  ): RecurrenceTemplateInput {
    const template: RecurrenceTemplateInput = {
      title: input.title,
    }
    if (input.body !== undefined) template.body = input.body
    if (input.owner !== undefined) template.owner = input.owner
    if (input.priority !== undefined) template.priority = input.priority
    if (input.labels !== undefined) template.labels = input.labels
    if (input.metadata !== undefined) template.metadata = input.metadata
    return template
  }

  function recurrenceTemplateUpdate(
    input: NonNullable<KataPatchRecurrenceInput['template']>,
  ): RecurrenceTemplateUpdateInput {
    const template: RecurrenceTemplateUpdateInput = {}
    if (input.title !== undefined) template.title = input.title
    if (input.body !== undefined) template.body = input.body
    if (input.owner !== undefined) template.owner = input.owner
    if (input.clearOwner !== undefined) template.clear_owner = input.clearOwner
    if (input.priority !== undefined) template.priority = input.priority
    if (input.clearPriority !== undefined) template.clear_priority = input.clearPriority
    if (input.labels !== undefined) template.labels = input.labels
    if (input.metadata !== undefined) template.metadata = input.metadata
    return template
  }

  async function moveIssue(toProjectUID: string): Promise<boolean> {
    const selected = selectedIssue()
    const target = selected ? selectedMutationTarget(selected.uid) : undefined
    const revision = selected ? selectedRevision(selected.uid) : undefined
    if (!target || !revision) return false
    const startedOn = mutationLocation
    let warnings: string[] | undefined
    const accepted = await runMutation({ draft: toProjectUID, revision }, async (context) => {
      const result = await moveIssueRequest(
        { projectId: target.project_id, ref: target.ref },
        context.body({ to_project_uid: toProjectUID }, requestActor),
        { headers: context.headers },
      )
      if (result.status === 200 && result.data.warnings?.length) {
        warnings = result.data.warnings
      }
      return result
    })
    if (accepted && warnings?.length) {
      mutationWarnings.set(startedOn, warnings.join(' '))
    }
    return accepted
  }

  async function assignOwner(uid: string, owner: string): Promise<boolean> {
    const target = selectedMutationTarget(uid)
    if (!target) return false
    return runTaskMutation({ draft: owner }, (context) =>
      assignIssue(
        { projectId: target.project_id, ref: target.ref },
        context.body({ owner }, requestActor),
      ),
    )
  }

  async function unassignOwner(uid: string): Promise<boolean> {
    const target = selectedMutationTarget(uid)
    if (!target) return false
    return runTaskMutation({}, (context) =>
      unassignIssue(
        { projectId: target.project_id, ref: target.ref },
        context.body({}, requestActor),
      ),
    )
  }

  async function claimAssignment(uid: string, ttlSeconds: number): Promise<boolean> {
    const target = selectedMutationTarget(uid)
    if (!target) return false
    return runTaskMutation({ draft: ttlSeconds }, (context) =>
      claimIssueRequest(
        { projectId: target.project_id, ref: target.ref },
        context.body({ ttl_seconds: ttlSeconds }, requestActor),
        { headers: context.headers },
      ),
    )
  }

  async function setPriority(uid: string, priority: number | null): Promise<boolean> {
    const target = selectedMutationTarget(uid)
    if (!target) return false
    return runTaskMutation({ draft: priority }, (context) =>
      setIssuePriority(
        { projectId: target.project_id, ref: target.ref },
        context.body(priority === null ? {} : { priority }, requestActor),
      ),
    )
  }

  async function addLabel(uid: string, label: string): Promise<boolean> {
    const target = selectedMutationTarget(uid)
    if (!target) return false
    return runTaskMutation({ draft: label }, (context) =>
      addLabelRequest(
        { projectId: String(target.project_id), ref: target.ref },
        context.body({ label }, requestActor),
      ),
    )
  }

  async function removeLabel(uid: string, label: string): Promise<void> {
    const target = selectedMutationTarget(uid)
    if (!target) return
    await runTaskMutation({ draft: label }, () =>
      removeLabelRequest(
        { projectId: target.project_id, ref: target.ref, label },
        authority?.snapshot?.capabilities.actor_policy === 'identity'
          ? undefined
          : { actor: requestActor },
      ),
    )
  }

  async function closeIssue(request: KataTaskCloseRequest): Promise<KataTaskCloseResult> {
    const selected = selectedIssue()
    const target = selected ? selectedMutationTarget(selected.uid) : undefined
    if (!target) return false
    // A repeat close answers success with changed=false and keeps none of this note.
    let repeated = false
    const ok = await runTaskMutation(
      { draft: request, actionKind: 'issue_closed' },
      async (context) => {
        const result = await closeIssueRequest(
          { projectId: target.project_id, ref: target.ref },
          context.body({ ...request }, requestActor),
          { headers: { 'X-Kata-Surface': 'web' } },
        )
        repeated = result.status === 200 && !result.data.changed
        return result
      },
    )
    // The form says so itself, since the refreshed task can't when that refresh fails.
    return ok && repeated ? 'already-closed' : ok
  }

  async function reopenIssue(): Promise<void> {
    const selected = selectedIssue()
    const target = selected ? selectedMutationTarget(selected.uid) : undefined
    if (!target) return
    await runTaskMutation({}, (context) =>
      reopenIssueRequest(
        { projectId: target.project_id, ref: target.ref },
        context.body({}, requestActor),
      ),
    )
  }

  // Board cards act on any issue in the collection, not only the selected one.
  // A move is one mutation: its kata actions run in order and stop at the
  // first refusal, and the board refreshes once afterwards. Running each
  // action as its own mutation let the refresh after one action mark the
  // board unwritable before the next.
  //
  // Every guarded step sends If-Match with the revision it expects: the one
  // the board showed, then the one the step before returned. Label writes move
  // the revision too, so if anyone changed the issue since the board showed
  // it, even by removing and re-adding needs-review, the daemon refuses and
  // the move stops before writing anything else. A step that returns a
  // revision more than one ahead also stops the move; see the loop below. The
  // claim route takes no If-Match; it refuses to take another actor's live
  // claim instead.
  //
  // A move is not fenced on draftFenceGeneration, deliberately. Its writes go
  // out one after another, so a session renewal would have to complete between
  // two steps of one move; the renewed session is the same browser user, and
  // every guarded step still checks the revision, so nothing the board did not
  // show can be overwritten.
  async function moveBoardIssue(
    issue: KataTaskSummary,
    plan: BoardMovePlan,
    run: typeof runTaskMutation = runMutation,
  ): Promise<boolean> {
    const target = { projectId: issue.project_id, ref: issue.uid }
    const identityPolicy = authority?.snapshot?.capabilities.actor_policy === 'identity'
    const metadata = plan.clearAttention?.metadata ?? {}
    let partial = false
    const accepted = await run({ draft: plan }, async (context) => {
      let revision = issue.revision
      const expected = () => ({ headers: { 'If-Match': `"rev-${revision}"` } })
      const steps: (() => Promise<MutationResult>)[] = []
      // Reopen first: a refused reopen then leaves the closed issue's
      // requests in place instead of clearing them for nothing.
      if (plan.reopen) {
        steps.push(() => reopenIssueRequest(target, context.body({}, requestActor), expected()))
      }
      if (Object.keys(metadata).length > 0) {
        steps.push(() =>
          patchIssueMetadata(target, context.body({ patch: metadata }, requestActor), expected()),
        )
      }
      for (const label of plan.clearAttention?.removeLabels ?? []) {
        steps.push(() =>
          removeLabelRequest(
            { ...target, label },
            identityPolicy ? undefined : { actor: requestActor },
            expected(),
          ),
        )
      }
      if (plan.claim) {
        steps.push(() => claimIssueRequest(target, context.body({}, requestActor)))
      }
      if (plan.release) {
        steps.push(() => unassignIssue(target, context.body({}, requestActor), expected()))
      }
      let result: MutationResult = { status: 204, headers: new Headers(), data: {} }
      for (const [index, step] of steps.entries()) {
        result = await step()
        if (result.status < 200 || result.status >= 300) break
        if (index === steps.length - 1) break
        partial = true
        // The check guards the next step, so the last step skips it: a claim
        // that first clears an expired assignment moves the revision by two.
        // Otherwise each write moves the revision by exactly one, or not at
        // all when it changes nothing. Some routes read the issue back after
        // committing, so a larger jump means someone else wrote in between:
        // stop as the daemon would on a stale If-Match.
        const returned = returnedRevision(result.data)
        if (returned !== undefined && returned !== revision && returned !== revision + 1) {
          return {
            status: 412,
            headers: new Headers(),
            data: { code: 'revision_conflict', detail: `issue revision is ${returned}` },
          }
        }
        revision = returned ?? revision
      }
      return result
    })
    if (!accepted && partial && mutationState.kind === 'domain-error') await refreshSnapshot(true)
    return accepted
  }

  // The issue revision a write returned, so the next step can expect it.
  function returnedRevision(data: unknown): number | undefined {
    if (typeof data !== 'object' || data === null) return undefined
    const issue = (data as { issue?: { revision?: unknown } }).issue
    return typeof issue?.revision === 'number' ? issue.revision : undefined
  }

  // The board's "Ask…": the same request `kata notify <ref> --to <to>` sends.
  // replace:false keeps an unread request the recipient already holds (the
  // daemon answers 409 notification_held), and keeps the browser as the sender
  // on a push-enabled spoke, so the browser's own request stays out of its
  // Needs attention. A daemon older than API 0.78.0 rejects the field; sending
  // without it there would overwrite the unread request, so ask for an upgrade.
  function askBoardIssue(issue: KataTaskSummary, to: string, message: string): Promise<boolean> {
    return runMutation({ draft: message }, async (context) => {
      const result = await notifyIssue(
        { projectId: String(issue.project_id), ref: issue.uid },
        context.body({ to, message, replace: false }, requestActor),
        { headers: context.headers },
      )
      if (!rejectsReplaceField(result)) return result
      return {
        status: 400,
        headers: result.headers,
        data: {
          error: {
            code: 'upgrade_required',
            message: 'Upgrade the selected daemon to send requests from the board.',
          },
        },
      }
    })
  }

  // How a daemon older than API 0.78.0 answers a request carrying replace.
  function rejectsReplaceField(result: MutationResult): boolean {
    if (result.status !== 400) return false
    const error = (result.data as { error?: { code?: unknown; message?: unknown } } | undefined)
      ?.error
    return (
      error?.code === 'validation' &&
      typeof error.message === 'string' &&
      error.message.includes('replace: unexpected property')
    )
  }

  function completeBoardIssue(
    issue: KataTaskSummary,
    request: KataTaskCloseRequest,
  ): Promise<boolean> {
    // Close only the issue the board showed, like every other board move. The
    // daemon requires the close retry protocol whenever If-Match is sent.
    return runMutation({ draft: request, actionKind: 'issue_closed' }, (context) =>
      closeIssueRequest(
        { projectId: issue.project_id, ref: issue.uid },
        context.body({ ...request, retry_protocol: 'close-v1' }, requestActor),
        { headers: { 'X-Kata-Surface': 'web', 'If-Match': `"rev-${issue.revision}"` } },
      ),
    )
  }

  // A card added from the board's Open column, created in that project.
  let pendingBoardCreate: { identity: string; key: string } | undefined
  async function createBoardIssue(projectID: number, title: string, forceNew?: boolean) {
    const identity = JSON.stringify([projectID, title])
    const create =
      pendingBoardCreate?.identity === identity
        ? pendingBoardCreate
        : { identity, key: createULID() }
    pendingBoardCreate = create
    const accepted = await runMutation(
      { draft: title, createKey: create.key, actionKind: 'issue_created' },
      (context) =>
        createIssueRequest(
          { projectId: String(projectID) },
          context.body({ title, ...(forceNew ? { force_new: true } : {}) }, requestActor),
          { headers: { 'Idempotency-Key': create.key, 'X-Kata-Surface': 'web' } },
        ),
    )
    if (accepted) {
      pendingBoardCreate = undefined
      return true
    }
    const duplicate = takeDuplicateCandidates()
    return duplicate ? { candidates: duplicate.candidates } : false
  }

  function showMoreBoardDone(): void {
    boardClosedLimit = Math.min(boardClosedLimit + defaultDoneLimit, maxDoneLimit)
    void refreshSnapshot(false)
  }

  async function showMoreLogbook(): Promise<void> {
    const { intent, loading } = snapshots.state
    if (loading || route.kind === 'route-error' || route.view !== 'logbook') return
    if (intent?.view !== 'logbook') return
    // The accepted snapshot's page, not the requested limit, which a failed
    // replacement of an earlier request can leave ahead of it.
    const accepted = intent.closedLimit ?? 'all'
    if (accepted === 'all') return
    // Set before refreshing so a refresh from any other source asks for the
    // same page instead of aborting this one.
    const nextLimit = accepted >= maxDoneLimit ? 'all' : accepted + logbookPageSize
    logbookLimit = nextLimit
    await refreshSnapshot(false)
    // A refresh can replace this request, so wait for the newest one. A failed
    // page falls back to the accepted one; a reset one leaves the limit to
    // whichever load replaced it.
    await snapshots.settled()
    if (snapshots.state.error && logbookLimit === nextLimit) logbookLimit = accepted
  }

  function serializeFilters(value: AppRoute): string {
    return JSON.stringify(value.filters)
  }

  async function runMutation(
    options: { draft?: unknown; revision?: string; createKey?: string; actionKind?: string },
    mutate: (context: MutationContext) => Promise<MutationResult>,
    controller: MutationController = mutations,
  ): Promise<boolean> {
    mutationPending = true
    const startedOn = mutationLocation
    try {
      mutationWarnings.delete(startedOn)
      const result = await controller.execute(options, mutate)
      mutationState = { ...controller.state }
      const message = mutationMessage(mutationState)
      if (message) mutationMessages.set(startedOn, mutationState)
      else mutationMessages.delete(startedOn)
      if (options.actionKind && message) reportOutcome('error_shown', options.actionKind)
      return result !== false
    } finally {
      mutationPending = false
    }
  }

  // A write to the open task, whose result shows in the task pane.
  function runTaskMutation(
    options: Parameters<typeof runMutation>[0],
    mutate: (context: MutationContext) => Promise<MutationResult>,
  ): Promise<boolean> {
    const uid = selectedIssue()?.uid
    const controller = new MutationController({
      authority: mutationAuthority,
      refresh: () => refreshEditedTask(uid),
      onAuthenticationRequired: requireAuthentication,
    })
    return runMutation(options, mutate, controller)
  }

  const mutationMessages = new SvelteMap<string, MutationState>()
  const mutationWarnings = new SvelteMap<string, string>()
  function locationFor(shown: KataRoute): string {
    if (shown.kind === 'route-error') return shown.path
    const account = authority?.snapshot?.capabilities.account
    const target = shown.issueUID ?? [shown.view, shown.section, shown.projectUID, shown.board]
    return JSON.stringify([activeDaemonID, account, target])
  }
  const mutationLocation = $derived(locationFor(acceptedRoute ?? route))

  // Keep late results until their task is shown. A pending route still shows the old task.
  const shownLocation = $derived(
    mode === 'ready' && mutationLocation === locationFor(route) ? mutationLocation : undefined,
  )
  $effect(() => {
    const location = shownLocation
    return () => {
      if (location) {
        mutationMessages.delete(location)
        mutationWarnings.delete(location)
      }
    }
  })

  function selectedIssue(): NonNullable<UISnapshot['selected']>['issue'] | undefined {
    return authority?.snapshot?.selected?.issue
  }

  function selectedMutationTarget(uid: string): { project_id: number; ref: string } | undefined {
    const selected = selectedIssue()
    return selected?.uid === uid
      ? { project_id: selected.project_id, ref: selected.uid }
      : undefined
  }

  function selectedRevision(uid: string): string | undefined {
    const selected = selectedIssue()
    return selected?.uid === uid ? `"rev-${selected.revision}"` : undefined
  }

  async function refreshMutationAuthority(): Promise<boolean> {
    const accepted = await refreshSnapshot(true)
    // A live update can replace this reload or queue another behind it, which
    // leaves authority withdrawn until the last one finishes.
    do await snapshots.settled()
    while (await invalidations.settled())
    return accepted && authority?.stale === false && authority.canMutate
  }

  // Editing resumes once the edited task is read back or the list has reloaded,
  // whichever comes first.
  async function refreshEditedTask(uid: string | undefined): Promise<boolean> {
    const selected = selectedIssue()
    const shown = snapshots.state.intent
    // Started first: it aborts any list load that began before the write.
    const reload = refreshMutationAuthority()
    // Another task may have been opened while the write was saving.
    if (!selected || selected.uid !== uid || !shown) return reload
    const intent: UISnapshotIntent = {
      view: 'all-open',
      statuses: [],
      owners: [],
      labels: [],
      relationships: [],
      selectedIssueUID: selected.uid,
      includeGraph: false,
      includeHistory: true,
      limit: 1,
    }
    if (selected.project_uid) intent.projectUID = selected.project_uid
    // The task's planning days are worked out in this zone.
    if (shown.timeZone) intent.timeZone = shown.timeZone
    const readBack = snapshots.patch(intent, withSelectedTask)
    return Promise.race([reload, readBack.then((patched) => patched || reload)])
  }

  function takeMutationState(): MutationState {
    const state = mutationState
    mutationMessages.forEach((entry, key) => entry === state && mutationMessages.delete(key))
    mutationState = { kind: 'idle' }
    return state
  }

  // The form or dialog that started the write shows its error, so the banner
  // stays quiet. A known validation detail becomes a next step for people.
  function actionFailure(
    recognises: (detail: string) => boolean,
    plain: string,
    fallback: string,
    state = takeMutationState(),
  ): string {
    if (state.kind === 'domain-error' && state.code === 'validation' && recognises(state.detail))
      return plain
    return mutationMessage(state) ?? fallback
  }

  function mutationMessage(state: MutationState = { kind: 'idle' }): string | undefined {
    if (state.kind === 'revision-conflict') {
      return `${state.code}: ${state.detail} Your draft was preserved.`
    }
    if (state.kind === 'domain-error') return `${state.code}: ${state.detail}`
    if (state.kind === 'uncertain') {
      return 'The write result is uncertain. Kata refreshed current authority before retry.'
    }
    if (state.kind === 'blocked') return "Can't make changes. Refresh or check access."
    return undefined
  }

  function initialMode(
    launchState: LaunchState,
    currentRoute: KataRoute,
    authentication: AuthenticationMode | undefined,
  ): ShellMode {
    if (launchState.kind === 'login') return 'login'
    if (loadSessionCredentials()) {
      return currentRoute.kind === 'route-error' ? 'route-error' : 'loading'
    }
    if (authentication === undefined) {
      return currentRoute.kind === 'route-error' ? 'route-error' : 'loading'
    }
    return authenticationView(authentication)
  }

  function authenticationView(authentication: AuthenticationMode | undefined): ShellMode {
    if (authentication === 'login') return 'login'
    return advertisedAuthentication === 'login' ? 'login' : 'launch'
  }

  function rejectCredentialsAndRequireAuthentication(): boolean {
    sessionEnded?.pause()
    fenceCredentialAudit()
    clearSessionCredentials()
    // Stored drafts predate the renewal from here on, even if the shell never mounts.
    new TaskDrafts().renewed()
    draftFenceGeneration += 1
    return requireAuthentication()
  }

  function requireAuthentication(): boolean {
    if (authenticationRecoveryPending || loadSessionCredentials() !== undefined) return false
    fenceCredentialAudit()
    scheduler.stop()
    invalidations.pause()
    if (!snapshots.state.authenticationRequired) snapshots.markAuthenticationRequired()
    returnPath = window.location.pathname + window.location.search
    if (
      (advertisedAuthentication === 'loopback' || advertisedAuthentication === 'proxy') &&
      selectedAuthentication === undefined &&
      automaticSessionAttempted !== advertisedAuthentication
    ) {
      authenticationRecoveryPending = true
      mode = authority?.snapshot ? 'ready' : 'loading'
      authenticationRecoveryCompletion = startAutomaticSession(returnPath, advertisedAuthentication)
      void authenticationRecoveryCompletion
      return true
    }
    mode = authenticationView(selectedAuthentication)
    return true
  }

  async function startAutomaticSession(
    requestedPath: string,
    authentication: 'loopback' | 'proxy',
  ): Promise<boolean> {
    automaticSessionAttempted = authentication
    localSignInRefused = false
    try {
      const session =
        authentication === 'proxy'
          ? await openTrustedProxySession(requestedPath)
          : await openLocalSession(requestedPath)
      if (destroyed) return false
      if (session) {
        // A proxy may sign in another account, as a token login can; loopback
        // cannot, so it keeps the screen and what is typed on it.
        if (authentication === 'proxy') clearLoadedData()
        invalidateDaemonRoster()
        let accepted = false
        try {
          accepted = await navigateAfterAuthentication(session.returnPath)
        } finally {
          authenticationRecoveryPending = false
        }
        if (!accepted && snapshots.state.authenticationRequired) requireAuthentication()
        return accepted
      }
      localSignInRefused = authentication === 'loopback'
    } catch {
      // Fall through to ordinary anonymous/login authority discovery.
    }
    authenticationRecoveryPending = false
    return startAuthority()
  }

  function signIn(): void {
    automaticSessionAttempted = undefined
    requireAuthentication()
  }

  async function startAuthority(): Promise<boolean> {
    scheduler.stop()
    const daemonAvailable = await loadDaemonRoster()
    if (destroyed || !daemonAvailable) return false
    const accepted = await invalidations.resume()
    if (destroyed) return false
    if (authority?.authenticationRequired) return false
    if (authority?.snapshot) automaticSessionAttempted = undefined
    if (authority?.snapshot) void loadReferences()
    if (authority?.snapshot) scheduler.start(authority.snapshot.capabilities.updates)
    if (authority?.snapshot) void refreshCredentials()
    return accepted
  }

  function readDaemonRoster(signal: AbortSignal): Promise<WebDaemonRoster> {
    return fetchWebDaemons(browserFetch, signal, explicitDaemonID)
  }

  // A direct target has no daemon switcher, but its link endpoint still applies
  // the active-profile check, so read only the roster's linking permission.
  // Linking stays unavailable until that permission is read.
  async function loadDirectLinkingPermission(): Promise<void> {
    directLinkingAbort?.abort()
    const abort = (directLinkingAbort = new AbortController())
    try {
      const roster = await fetchWebDaemons(directPermissionFetch, abort.signal)
      if (abort.signal.aborted || destroyed) return
      repositoryLinkingAllowed = roster.repositoryLinkingAllowed
    } catch {
      if (abort.signal.aborted || destroyed) return
      repositoryLinkingAllowed = false
    } finally {
      if (directLinkingAbort === abort) directLinkingAbort = undefined
    }
  }

  async function loadDaemonRoster(): Promise<boolean> {
    if (directDaemonTarget) {
      if (!daemonRosterLoaded) {
        daemonRosterLoaded = true
        daemonInfos = []
        repositoryLinkingAllowed = false
        activeDaemonID = undefined
      }
      void loadDirectLinkingPermission()
      return true
    }
    if (daemonRosterLoaded) return activeDaemonID !== undefined
    const retainedDaemonID = activeDaemonID
    daemonRosterAbort?.abort()
    const abort = (daemonRosterAbort = new AbortController())
    try {
      const roster = await readDaemonRoster(abort.signal)
      if (abort.signal.aborted || destroyed) return false
      const loadedDaemons = roster.daemons
      const nextDaemonID =
        loadedDaemons.find(
          (daemon) => daemon.id === retainedDaemonID && daemon.health !== 'upgrade_required',
        )?.id ??
        loadedDaemons.find(
          (daemon) => daemon.id === launchDaemonID && daemon.health !== 'upgrade_required',
        )?.id ??
        loadedDaemons.find((daemon) => daemon.default && daemon.health !== 'upgrade_required')
          ?.id ??
        loadedDaemons.find((daemon) => daemon.health !== 'upgrade_required')?.id
      if (retainedDaemonID !== undefined && nextDaemonID !== retainedDaemonID) {
        logbookLimit = logbookPageSize
        clearLoadedData()
        mode = 'loading'
      }
      daemonInfos = loadedDaemons
      repositoryLinkingAllowed = roster.repositoryLinkingAllowed
      daemonRosterLoaded = true
      activeDaemonID = nextDaemonID
      if (!activeDaemonID) {
        snapshots.clear()
        daemonError = 'No compatible Kata daemon is available'
        return false
      }
      daemonError = undefined
      if (activeDaemonID && window.location.pathname === routePath && !window.location.search) {
        const persisted = loadDaemonRoute(activeDaemonID)
        if (persisted) {
          history.replaceState(null, '', persisted)
          const restored = parseRoute(new URL(window.location.href))
          if (restored.kind !== 'route-error') route = restored
        }
      }
    } catch (error) {
      if (abort.signal.aborted || destroyed) return false
      if (
        isAuthenticationRequiredError(error) &&
        error instanceof AuthenticationRequiredError &&
        error.authenticationTransitioned
      ) {
        daemonError = undefined
        return false
      }
      clearLoadedData()
      mode = 'loading'
      daemonError = rosterUnavailable
      return false
    } finally {
      if (daemonRosterAbort === abort) daemonRosterAbort = undefined
    }
    return true
  }

  async function refreshDaemonRoster(): Promise<void> {
    if (directDaemonTarget) return loadDirectLinkingPermission()
    daemonRefreshAbort?.abort()
    const abort = (daemonRefreshAbort = new AbortController())
    try {
      const loaded = await readDaemonRoster(abort.signal)
      if (abort.signal.aborted || destroyed) return
      daemonInfos = loaded.daemons
      repositoryLinkingAllowed = loaded.repositoryLinkingAllowed
    } catch {
      // Keep the current roster when refresh fails.
    } finally {
      if (daemonRefreshAbort === abort) daemonRefreshAbort = undefined
    }
  }

  async function retryConnection(): Promise<void> {
    if (await startAuthority()) daemonError = undefined
  }

  async function switchDaemon(id: string): Promise<void> {
    if (daemonSwitching || authenticationRecoveryPending || id === activeDaemonID) return
    if (daemonInfos.find((daemon) => daemon.id === id)?.health === 'upgrade_required') return
    const sourceDaemon = activeDaemonID
    const sourceExplicitDaemon = explicitDaemonID
    const sourceRoute = route.kind === 'route-error' ? acceptedRoute : route
    if (sourceDaemon && sourceRoute) saveDaemonRoute(sourceDaemon, serializeRoute(sourceRoute))
    const restoredPath = loadDaemonRoute(id) ?? `${routePath}?view=all-open`
    const restored = parseRoute(new URL(restoredPath, window.location.origin))
    if (restored.kind === 'route-error') return

    logbookLimit = logbookPageSize
    daemonSwitching = true
    localSignInRefused = false
    daemonError = undefined
    scheduler.stop()
    invalidations.pause()
    fenceCredentialAudit()
    clearLoadedData()
    activeDaemonID = id
    saveDaemonSelection(id)
    explicitDaemonID = id
    linkUpgradeRequired = false
    route = restored
    history.replaceState(null, '', serializeRoute(restored))
    mode = 'loading'
    authenticationRecoveryCompletion = undefined
    const accepted = await startAuthority()
    // startAuthority() may begin automatic session recovery; read the field's
    // declared type instead of the narrowing from the reset above.
    const recovery = authenticationRecoveryCompletion as Promise<boolean> | undefined
    const recovered = !accepted && recovery ? await recovery : false
    if ((accepted || recovered) && activeDaemonID === id) {
      saveDaemonRoute(id, serializeRoute(restored))
      daemonSwitching = false
      if (authenticationRecoveryCompletion === recovery)
        authenticationRecoveryCompletion = undefined
      return
    }
    if (authority?.authenticationRequired) {
      daemonSwitching = false
      if (authenticationRecoveryCompletion === recovery)
        authenticationRecoveryCompletion = undefined
      return
    }

    if ((linkUpgradeRequired || currentRoute().kind === 'route-error') && activeDaemonID === id) {
      daemonSwitching = false
      return
    }

    daemonError = `Could not connect to ${id}`
    if (sourceDaemon && sourceRoute) {
      activeDaemonID = sourceDaemon
      saveDaemonSelection(sourceExplicitDaemon ?? '')
      explicitDaemonID = sourceExplicitDaemon
      route = sourceRoute
      acceptedRoute = undefined
      history.replaceState(null, '', serializeRoute(sourceRoute))
      snapshots.clear()
      await startAuthority()
    }
    daemonSwitching = false
    if (authenticationRecoveryCompletion === recovery) authenticationRecoveryCompletion = undefined
  }

  function showNewestFirst(next: AppRoute): boolean {
    if (
      daemonSwitching ||
      next.projectUID ||
      next.issueUID ||
      next.link ||
      next.board ||
      (next.view && next.view !== 'inbox' && next.view !== 'all-open') ||
      next.filters.status.length ||
      next.filters.owner.length ||
      next.filters.label.length ||
      next.filters.relationship.length ||
      next.filters.text
    )
      return false
    const sort = sortSetting().value
    return (
      sort.key === 'updated' && sort.direction === 'desc' && loadKataTaskColumnVisibility().updated
    )
  }

  async function refreshSnapshot(full: boolean): Promise<boolean> {
    if (route.kind === 'route-error') return false
    if (route.link && !route.issueUID) {
      linkUpgradeRequired = false
      const pending = route
      const link = route.link
      const daemonID = activeDaemonID
      mode = 'loading'
      try {
        const result = await resolveUIIssueReference({
          ref: link.issue,
          ...(link.scope ? { project: link.scope } : {}),
        })
        if (destroyed || route !== pending || daemonID !== activeDaemonID) return false
        if (result.status === 401) {
          snapshots.markAuthenticationRequired()
          requireAuthentication()
          return false
        }
        if (result.status === 422) {
          linkUpgradeRequired = true
          snapshots.markFailure('Upgrade the selected daemon to open short issue links.')
          return false
        }
        if (result.status === 404) {
          route = {
            kind: 'route-error',
            path: window.location.pathname + window.location.search,
            reason: 'issue_uid',
            searchRef: link.issue,
          }
          mode = 'route-error'
          return false
        }
        if (result.status !== 200) {
          snapshots.markFailure()
          return false
        }
        const resolved: AppRoute = { ...pending, issueUID: result.data.issue.uid }
        if (result.data.scope_project_uid) resolved.projectUID = result.data.scope_project_uid
        else delete resolved.projectUID
        route = resolved
      } catch {
        if (!destroyed && route === pending && daemonID === activeDaemonID) snapshots.markFailure()
        return false
      }
    }
    const snapshotRoute = currentRoute()
    if (snapshotRoute.kind === 'route-error') return false
    const loaded = snapshots.state.intent
    const intent = requestIntentForRoute(snapshotRoute, loaded)
    const pageAbort =
      !snapshots.state.snapshot && !preview && showNewestFirst(snapshotRoute)
        ? new AbortController()
        : undefined
    const page =
      pageAbort &&
      requestSnapshot({ ...intent, limit: 200 }, { signal: pageAbort.signal, full: true })
    const load = snapshots.load(intent, { full })
    const generation = snapshots.state.generation
    void page
      ?.then((response) => {
        const state = snapshots.state
        if (state.generation !== generation || !state.loading || response.status !== 200) return
        const snapshot = newestTopLevel(response.snapshot, snapshotRoute.view !== 'all-open')
        if (snapshot) {
          preview = { snapshot, route: snapshotRoute }
          mode = 'ready'
        }
      })
      .catch(() => {
        // The full request handles errors and retries.
      })
    const accepted = await load
    pageAbort?.abort()
    if (snapshots.state.authenticationRequired) {
      requireAuthentication()
      return false
    }
    // Compare both routes against the list held before the load. Otherwise
    // the click we just accepted looks like a refresh of the same task.
    const current = currentRoute()
    if (
      current.kind !== 'route-error' &&
      snapshots.state.snapshot &&
      snapshots.state.intent &&
      uiSnapshotIntentKey(snapshots.state.intent) ===
        uiSnapshotIntentKey(requestIntentForRoute(current, loaded))
    ) {
      acceptedRoute = current
      return accepted
    }
    return false
  }

  async function refreshCredentials(): Promise<void> {
    if (
      destroyed ||
      document.hidden ||
      route.kind === 'route-error' ||
      route.view !== 'settings' ||
      route.section !== 'access' ||
      authority?.snapshot?.capabilities.token_audit_read !== true
    ) {
      return
    }
    const generation = credentialGeneration + 1
    credentialGeneration = generation
    credentialAbort?.abort()
    const abort = new AbortController()
    credentialAbort = abort
    const daemonID = activeDaemonID
    credentialLoading = true
    credentialError = undefined
    try {
      const result = await listTokens({ signal: abort.signal })
      if (
        destroyed ||
        abort.signal.aborted ||
        generation !== credentialGeneration ||
        daemonID !== activeDaemonID
      ) {
        return
      }
      if (result.status === 200) {
        credentialTokens = result.data.tokens
        credentialError = undefined
      } else if (result.status === 401) {
        fenceCredentialAudit()
        requireAuthentication()
      } else {
        credentialTokens = []
        credentialError = "Couldn't load credentials."
      }
    } catch {
      if (
        !destroyed &&
        !abort.signal.aborted &&
        generation === credentialGeneration &&
        daemonID === activeDaemonID
      ) {
        credentialTokens = []
        credentialError = "Couldn't load credentials."
      }
    } finally {
      if (generation === credentialGeneration) credentialLoading = false
      if (credentialAbort === abort) credentialAbort = undefined
    }
  }

  function fenceCredentialAudit(): void {
    credentialGeneration += 1
    credentialAbort?.abort()
    credentialAbort = undefined
    credentialTokens = []
    credentialLoading = false
    credentialError = undefined
  }

  function isDaemonView(view: AppRoute['view']): boolean {
    return view === 'settings'
  }
</script>

<main aria-label="Kata" class="kata-app" class:ready={mode === 'ready' && !versionMismatch}>
  {#if mode === 'ready' && !versionMismatch}<h1 class="kit-sr-only">Kata</h1>{/if}
  {#if versionMismatch}
    <VersionMismatch />
  {:else if mode === 'loading'}
    {#if daemonError}
      <StatusPage alert tone="danger" title="Can't reach a server" description={daemonError}>
        <Button
          tone="info"
          surface="solid"
          label="Try again"
          onclick={() => void startAuthority()}
        />
        {#if daemonInfos.length > 0}
          <KataDaemonSwitcher
            daemons={daemonInfos}
            activeId={activeDaemonID}
            activeStatusLabel={daemonError}
            activeStatusTone="error"
            disabled={daemonSwitching}
            onSelect={(id: string) => void switchDaemon(id)}
            onOpen={() => void refreshDaemonRoster()}
          />
        {/if}
      </StatusPage>
    {:else if authority?.error && !authority.loading && !authority.authenticationRequired}
      <StatusPage
        alert
        tone="danger"
        title="Kata couldn't load this workspace"
        description={authority.error}
      >
        <Button tone="info" surface="solid" label="Retry" onclick={() => void startAuthority()} />
        {#if daemonInfos.length > 0}
          <KataDaemonSwitcher
            daemons={daemonInfos}
            activeId={activeDaemonID}
            activeStatusLabel={daemonError}
            activeStatusTone={daemonError ? 'error' : undefined}
            disabled={daemonSwitching}
            onSelect={(id: string) => void switchDaemon(id)}
            onOpen={() => void refreshDaemonRoster()}
          />
        {/if}
      </StatusPage>
    {:else}
      <Spinner label="Loading" />
    {/if}
  {:else if route.kind === 'route-error'}
    <RouteError
      {route}
      onSearch={search}
      onOpenInbox={() =>
        navigate({
          kind: 'kata',
          view: 'inbox',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [], text: '' },
        })}
    />
  {:else}
    {#if mode === 'launch'}
      <LaunchHint help={launchHelp} onSignIn={signIn} />
    {:else if mode === 'login'}
      <LoginView {returnPath} onLogin={login} />
    {/if}
    {#if daemonInfos.length > 0 && (mode === 'launch' || mode === 'login')}
      <KataDaemonSwitcher
        daemons={daemonInfos}
        activeId={activeDaemonID}
        activeStatusLabel={daemonError}
        activeStatusTone={daemonError ? 'error' : undefined}
        disabled={daemonSwitching}
        onSelect={(id: string) => void switchDaemon(id)}
        onOpen={() => void refreshDaemonRoster()}
      />
    {/if}
    {#if shellSnapshot && authority && mode === 'ready'}
      {@const shownRoute = acceptedRoute ?? preview?.route ?? route}
      <!-- A new account starts with nothing the last one typed. -->
      {#key shellSnapshot.capabilities.account}
        <AppShell
          {syncRefreshGeneration}
          {searchSettingsPostFetch}
          route={shownRoute}
          requestedRoute={route !== shownRoute ? route : undefined}
          onSearchEmpty={() => reportOutcome('search_empty')}
          snapshot={shellSnapshot}
          selfActor={shellSnapshot.capabilities.actor_policy === 'identity'
            ? shellSnapshot.capabilities.account
            : requestActor}
          partial={preview !== undefined}
          loading={authority.loading}
          canMutate={authority.canMutate}
          {mutationPending}
          listBehind={authority.listBehind}
          mutationMessage={shownLocation &&
            (mutationMessage(mutationMessages.get(shownLocation)) ??
              mutationWarnings.get(shownLocation))}
          mutationTone={shownLocation &&
          !mutationMessage(mutationMessages.get(shownLocation)) &&
          mutationWarnings.has(shownLocation)
            ? 'warning'
            : 'error'}
          onDismissMutationMessage={() => {
            mutationMessages.delete(mutationLocation)
            mutationWarnings.delete(mutationLocation)
          }}
          draftResetGeneration={authority.cursor}
          {draftFenceGeneration}
          {preferences}
          daemons={daemonInfos}
          {repositoryLinkingAllowed}
          {activeDaemonID}
          {directDaemonTarget}
          {daemonSwitching}
          reconnecting={liveUpdatesReconnecting}
          stale={authority.stale}
          readOnly={!shellSnapshot.capabilities.writable}
          {daemonError}
          {credentialTokens}
          {credentialLoading}
          {credentialError}
          issuedToken={!authority.loading &&
          !authority.stale &&
          !authority.authenticationRequired &&
          issued?.daemonID === activeDaemonID &&
          issued?.account === shellSnapshot.capabilities.account
            ? issued?.plaintext
            : undefined}
          onIssued={(
            plaintext: string,
            daemonID: string | undefined,
            account: string | undefined,
          ) => (issued = { daemonID, account, plaintext })}
          onDismissIssued={() => (issued = undefined)}
          onAccessMutation={(
            draft: unknown,
            mutate: (context: MutationContext) => Promise<MutationResult>,
          ) => runMutation({ draft }, mutate, accessMutations)}
          onRefreshCredentials={refreshCredentials}
          canAdministerDaemon={canAdministerDaemon()}
          daemonSettingsSelected={daemonSettingsSelected()}
          onDaemonSettingsSaved={daemonSettingsChanged}
          onSelectDaemon={(id: string) => void switchDaemon(id)}
          onOpenDaemon={() => void refreshDaemonRoster()}
          onRetryConnection={retryConnection}
          onPreferencesChange={(next: Preferences) => setting.set(next)}
          {ownerOptions}
          onNavigate={navigate}
          onShowAround={createGettingStarted}
          onImportGitHub={importGitHubIssues}
          onCreateProject={createProject}
          onListFolders={listFolders}
          onLinkRepository={linkRepository}
          onCreateIssue={createIssue}
          {searchReferences}
          onMoveIssue={moveIssue}
          onPatchMetadata={patchMetadata}
          onUploadAttachment={attachFile}
          onAddComment={addComment}
          onEditIssue={editIssue}
          onAssignOwner={assignOwner}
          onClaimAssignment={claimAssignment}
          onUnassignOwner={unassignOwner}
          onSetPriority={setPriority}
          onAddLabel={addLabel}
          onRemoveLabel={removeLabel}
          onCloseIssue={closeIssue}
          onReopenIssue={reopenIssue}
          {recurrenceRevision}
          onCreateRecurrence={createRecurrence}
          onPatchRecurrence={patchRecurrence}
          onDeleteRecurrence={deleteRecurrence}
          onMoveBoardIssue={moveBoardIssue}
          onMarkHandled={(issue: KataTaskSummary, plan: BoardMovePlan) =>
            moveBoardIssue(issue, plan, runTaskMutation)}
          onCompleteBoardIssue={completeBoardIssue}
          onAskBoardIssue={askBoardIssue}
          onShowMoreBoardDone={showMoreBoardDone}
          onShowMoreLogbook={() => void showMoreLogbook()}
          onCreateBoardIssue={createBoardIssue}
        />
      {/key}
    {/if}
  {/if}
</main>
<!-- An anonymous viewer has no session, so its claim would open the sign-in page. -->
{#if mode === 'ready' && !versionMismatch && !inHostTab && loadSessionCredentials() !== undefined}
  <PromoNotice fetch={browserFetch} onReport={reportPromo} />
{/if}
