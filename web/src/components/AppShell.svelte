<script lang="ts">
  import { onMount, tick, untrack } from 'svelte'
  import { MediaQuery } from 'svelte/reactivity'
  import {
    Button,
    CopyCommand,
    DetailDrawer,
    EmptyState,
    MEDIA,
    Notice,
    IconButton,
    Checkbox,
    PageHeader,
    SegmentedControl,
    SidebarToggle,
    SplitResizeHandle,
    type SplitResizeEvent,
    Tooltip,
    TopBar,
    type TypeaheadOption,
    foldText,
  } from '@kenn-io/kit-ui'
  import KanbanIcon from '@lucide/svelte/icons/square-kanban'
  import ListIcon from '@lucide/svelte/icons/list'
  import LayoutPanelLeftIcon from '@lucide/svelte/icons/layout-panel-left'
  import LayoutPanelTopIcon from '@lucide/svelte/icons/layout-panel-top'
  import MenuIcon from '@lucide/svelte/icons/menu'
  import PlusIcon from '@lucide/svelte/icons/plus'

  import type { TokenOut, UIFoldersResponseBody, UIIssueReference } from '../lib/api/generated'
  import { applicationRoutePath } from '../lib/applicationBase'
  import { loadLoginID } from '../lib/auth/session'
  import { defaultCronRoute, type CronRouteState } from '../lib/cron/route'
  import type { WebDaemonInfo } from '../lib/daemons/client'
  import {
    serializeRoute,
    type KataRoute,
    type SettingsSectionID,
    type ShareableFilters,
    type SystemView,
  } from '../lib/router'
  import {
    deriveKataAreas,
    defaultKataTaskSearchFilters,
    projectKataWorkspaceView,
    type KataCurrentView,
  } from '../lib/kata/authority'
  import type { BoardMovePlan } from '../lib/kata/board'
  import { attentionViewer } from '../lib/kata/attention'
  import { TaskDrafts, type ChildParent } from '../lib/kata/taskDrafts'
  import { createKataLinkFilters, type KataLinkFilters } from '../lib/kata/linkFilters'
  import {
    normalizeKataUIList,
    normalizeKataUISnapshot,
    withPendingSelection,
  } from '../lib/kata/projection'
  import { localDateString } from '../lib/kata/dates'
  import type {
    KataCreatedProject,
    KataCommentReplyIntent,
    KataTaskCloseRequest,
    KataTaskCloseResult,
    KataTaskEditPatch,
    KataTaskSearchFilters,
    KataTaskDetail,
    KataTaskStatusFilter,
    KataTaskSummary,
    KataTaskViewName,
  } from '../lib/kata/types'
  import {
    collectionIntentKey,
    snapshotIntentForRoute,
    type UISnapshot,
  } from '../lib/state/snapshot'
  import {
    defaultPreferences,
    maxSidebarWidth,
    minSidebarWidth,
    type Preferences,
  } from '../lib/state/preferences'
  import AccessManagement from './AccessManagement.svelte'
  import AddRepositoryDialog from './AddRepositoryDialog.svelte'
  import AgentSetupPrompt from './AgentSetupPrompt.svelte'
  import DisplayMenu from './DisplayMenu.svelte'
  import TaskTreeToggle from './TaskTreeToggle.svelte'
  import IssueBoard from './IssueBoard.svelte'
  import type { MutationContext, MutationResult } from '../lib/mutations/controller'
  import CredentialAudit from './CredentialAudit.svelte'
  import ProjectSyncStatus from './ProjectSyncStatus.svelte'
  import IssueSyncStatus from './IssueSyncStatus.svelte'
  import { maxDoneLimit } from '../lib/kata/doneLimits'
  import IssueCollection from './IssueCollection.svelte'
  import IssueDetail from './IssueDetail.svelte'
  import type { IssueNavigationTarget } from './issueEditorProps'
  import IssueFilters from './IssueFilters.svelte'
  import IssueGraph from './IssueGraph.svelte'
  import KataDaemonSwitcher from './KataDaemonSwitcher.svelte'
  import type { MatchingTask } from './MatchingTasks.svelte'
  import QuickCapture from './QuickCapture.svelte'
  import ProjectRecurrences from './ProjectRecurrences.svelte'
  import SearchSettings from './SearchSettings.svelte'
  import SettingsView from './SettingsView.svelte'
  import CronPage from './CronPage.svelte'
  import DaemonSettings from './DaemonSettings.svelte'
  import DocbankSettings from './DocbankSettings.svelte'
  import Sidebar from './Sidebar.svelte'
  import SplitLayout from './SplitLayout.svelte'

  type AppRoute = Exclude<KataRoute, { kind: 'route-error' }>

  interface Props {
    syncRefreshGeneration?: number
    route: AppRoute
    requestedRoute?: AppRoute | undefined
    snapshot: UISnapshot
    selfActor?: string | undefined
    partial?: boolean
    loading: boolean
    canMutate: boolean
    mutationPending: boolean
    /** The list, and so the board's revisions, predates the last edit. */
    listBehind?: boolean | undefined
    mutationMessage?: string | undefined
    onDismissMutationMessage?: (() => void) | undefined
    draftResetGeneration: number
    draftFenceGeneration?: number | undefined
    ownerOptions: TypeaheadOption[]
    preferences?: Preferences | undefined
    daemons?: WebDaemonInfo[] | undefined
    repositoryLinkingAllowed?: boolean | undefined
    activeDaemonID?: string | undefined
    /** The page was launched against one direct target, which a new tab must keep. */
    directDaemonTarget?: boolean | undefined
    daemonSwitching?: boolean | undefined
    reconnecting?: boolean | undefined
    stale?: boolean | undefined
    readOnly?: boolean | undefined
    daemonError?: string | undefined
    credentialTokens?: readonly TokenOut[] | undefined
    credentialLoading?: boolean | undefined
    credentialError?: string | undefined
    issuedToken?: string | undefined
    onIssued?:
      | ((token: string, daemonID: string | undefined, account: string | undefined) => void)
      | undefined
    onDismissIssued?: (() => void) | undefined
    searchSettingsPostFetch?: typeof fetch | undefined
    canAdministerDaemon?: boolean | undefined
    /** The page's own daemon is selected and signed in, even while its authority refreshes. */
    daemonSettingsSelected?: boolean | undefined
    onDaemonSettingsSaved?: (() => void) | undefined
    onPreferencesChange?: ((preferences: Preferences) => void) | undefined
    onSelectDaemon?: ((id: string) => void) | undefined
    onOpenDaemon?: (() => void) | undefined
    onRetryConnection?: (() => Promise<void>) | undefined
    onAccessMutation?:
      | ((
          draft: unknown,
          mutate: (context: MutationContext) => Promise<MutationResult>,
        ) => Promise<boolean>)
      | undefined
    onRefreshCredentials?: (() => void | Promise<void>) | undefined
    onSearchEmpty?: (() => void) | undefined
    onNavigate: (route: AppRoute) => void | Promise<void>
    onShowAround: () => Promise<void>
    onImportGitHub: (repository: string) => Promise<void>
    onCreateProject: (name: string, designateInbox?: boolean) => Promise<KataCreatedProject>
    onListFolders?: ((path?: string) => Promise<UIFoldersResponseBody>) | undefined
    /** Links a checkout and resolves to its project's UID. */
    onLinkRepository?:
      | ((path: string, name?: string) => Promise<{ projectUID: string; warning?: string }>)
      | undefined
    onCreateIssue: (
      title: string,
      parent?: ChildParent,
      target?: string | { id: number; uid: string },
      forceNew?: boolean,
    ) => void | Promise<void>
    searchReferences: (query: string, projectUID?: string) => Promise<UIIssueReference[]>
    onMoveIssue: (toProjectUID: string) => boolean | Promise<boolean>
    onPatchMetadata: (uid: string, patch: Record<string, unknown>) => boolean | Promise<boolean>
    onUploadAttachment?: ((uid: string, file: File) => Promise<void>) | undefined
    onAddComment: (
      uid: string,
      body: string,
      reply?: KataCommentReplyIntent,
    ) => boolean | Promise<boolean>
    onEditIssue: (uid: string, patch: KataTaskEditPatch) => boolean | Promise<boolean>
    onAssignOwner: (uid: string, owner: string) => boolean | Promise<boolean>
    onClaimAssignment?:
      | ((uid: string, ttlSeconds: number) => boolean | Promise<boolean>)
      | undefined
    onUnassignOwner: (uid: string) => boolean | Promise<boolean>
    onSetPriority: (uid: string, priority: number | null) => boolean | Promise<boolean>
    onAddLabel: (uid: string, label: string) => boolean | Promise<boolean>
    onRemoveLabel: (uid: string, label: string) => void | Promise<void>
    onCloseIssue: (
      request: KataTaskCloseRequest,
    ) => KataTaskCloseResult | Promise<KataTaskCloseResult>
    onReopenIssue: () => void | Promise<void>
    recurrenceRevision?: number
    onCreateRecurrence: (
      projectID: number,
      input: import('../lib/kata/types').KataCreateRecurrenceInput,
    ) => Promise<void>
    onPatchRecurrence: (
      recurrence: import('../lib/kata/types').KataRecurrence,
      input: import('../lib/kata/types').KataPatchRecurrenceInput,
      etag: string,
    ) => Promise<void>
    onDeleteRecurrence: (recurrence: import('../lib/kata/types').KataRecurrence) => Promise<void>
    onMoveBoardIssue?:
      | ((issue: KataTaskSummary, plan: BoardMovePlan) => Promise<boolean>)
      | undefined
    onMarkHandled?: Props['onMoveBoardIssue']
    /** Sends a `kata notify` request from a board card. */
    onAskBoardIssue?:
      | ((issue: KataTaskSummary, to: string, message: string) => Promise<boolean>)
      | undefined
    onCompleteBoardIssue?:
      | ((issue: KataTaskSummary, request: KataTaskCloseRequest) => Promise<boolean>)
      | undefined
    /** Creates an issue in a project from the board's Open column. */
    onCreateBoardIssue?:
      | ((
          projectID: number,
          title: string,
          forceNew?: boolean,
        ) => Promise<boolean | { candidates: MatchingTask[] }>)
      | undefined
    /** Loads the next page of the board's closed issues from the server. */
    onShowMoreBoardDone?: (() => void) | undefined
    onShowMoreLogbook?: (() => void) | undefined
  }

  let {
    syncRefreshGeneration = 0,
    route: acceptedRoute,
    requestedRoute = undefined,
    snapshot,
    selfActor = undefined,
    partial = false,
    loading,
    canMutate,
    mutationPending,
    listBehind = false,
    mutationMessage = undefined,
    onDismissMutationMessage = undefined,
    draftResetGeneration,
    draftFenceGeneration = 0,
    ownerOptions,
    preferences = defaultPreferences,
    daemons = [],
    repositoryLinkingAllowed = false,
    activeDaemonID = undefined,
    directDaemonTarget = false,
    daemonSwitching = false,
    reconnecting = false,
    stale = false,
    readOnly = false,
    daemonError = undefined,
    credentialTokens = [],
    credentialLoading = false,
    credentialError = undefined,
    issuedToken = undefined,
    onIssued = undefined,
    onDismissIssued = undefined,
    searchSettingsPostFetch = fetch,
    canAdministerDaemon = false,
    daemonSettingsSelected = false,
    onDaemonSettingsSaved = () => {},
    onPreferencesChange = () => {},
    onSelectDaemon = () => {},
    onOpenDaemon = () => {},
    onRetryConnection = async () => {},
    onAccessMutation = undefined,
    onRefreshCredentials = () => {},
    onSearchEmpty = undefined,
    onNavigate,
    onShowAround,
    onImportGitHub,
    onCreateProject,
    onListFolders = undefined,
    onLinkRepository = undefined,
    onCreateIssue,
    searchReferences,
    onMoveIssue,
    onPatchMetadata,
    onUploadAttachment,
    onAddComment,
    onEditIssue,
    onAssignOwner,
    onClaimAssignment = async () => false,
    onUnassignOwner,
    onSetPriority,
    onAddLabel,
    onRemoveLabel,
    onCloseIssue,
    onReopenIssue,
    recurrenceRevision = 0,
    onCreateRecurrence,
    onPatchRecurrence,
    onDeleteRecurrence,
    onMoveBoardIssue = async () => false,
    onMarkHandled,
    onCompleteBoardIssue = async () => false,
    onAskBoardIssue = undefined,
    onShowMoreBoardDone = undefined,
    onShowMoreLogbook = undefined,
    onCreateBoardIssue = undefined,
  }: Props = $props()

  // A detail response keeps the same list arrays. Track them independently
  // so changing selection doesn't normalize and sort every task again.
  const catalog = $derived(snapshot.catalog)
  const collection = $derived(snapshot.collection)
  const collectionLinks = $derived(snapshot.collection_links)
  const list = $derived(
    normalizeKataUIList({ catalog, collection, collection_links: collectionLinks }),
  )
  let acceptedProjection = $derived(normalizeKataUISnapshot(snapshot, list.fetched_at, list))
  // A click on another task in the loaded list shows that task at once, from the
  // list's copy of it, while App loads the snapshot that carries its comments,
  // links, and history. Any other route change waits for its snapshot.
  let pendingSelection = $derived.by(() => {
    if (!requestedRoute?.issueUID || requestedRoute.graph) return undefined
    if (requestedRoute.view === 'settings' || acceptedRoute.view === 'settings') {
      return undefined
    }
    if (
      collectionIntentKey(snapshotIntentForRoute(requestedRoute)) !==
      collectionIntentKey(snapshotIntentForRoute(acceptedRoute))
    ) {
      return undefined
    }
    return withPendingSelection(acceptedProjection, requestedRoute.issueUID)
  })
  let route = $derived(pendingSelection && requestedRoute ? requestedRoute : acceptedRoute)
  let projection = $derived(pendingSelection ?? acceptedProjection)

  let connectionNow = $state(Date.now())
  let today = $derived(localDateString(new Date(connectionNow)))
  onMount(() => {
    const timer = setInterval(() => {
      connectionNow = Date.now()
    }, 1000)
    return () => clearInterval(timer)
  })
  let activeConnection = $derived(daemons.find((daemon) => daemon.id === activeDaemonID))
  // Name the selected remote daemon in commands the user copies, so they target
  // that server rather than the local default.
  let attachmentDaemonName = $derived(
    activeConnection?.local === false ? activeConnection.id : undefined,
  )
  // `kata init` and agent setup reach only a daemon on this machine, and only
  // when the CLI's active daemon is that one too. A server opened directly also
  // reports itself as its own local daemon.
  let localDaemon = $derived(
    repositoryLinkingAllowed &&
      (activeConnection ? activeConnection.local === true : !activeDaemonID) &&
      loopbackHost(globalThis.location?.hostname ?? ''),
  )
  let credentialExpired = $derived(
    snapshot.capabilities.expires_at !== undefined &&
      Date.parse(snapshot.capabilities.expires_at) <= connectionNow,
  )
  let connectionStatus = $derived(
    daemonSwitching
      ? 'Connecting'
      : activeConnection?.health === 'auth_required' ||
          /authentication required/i.test(daemonError ?? '')
        ? 'Authentication required'
        : credentialExpired
          ? 'Credential expired'
          : reconnecting
            ? 'Reconnecting'
            : stale || daemonError
              ? 'Connection unavailable'
              : activeConnection?.health === 'upgrade_required'
                ? 'Upgrade required'
                : readOnly || !snapshot.capabilities.writable
                  ? 'Read-only'
                  : 'Connected',
  )
  const actorlessConnectionLabels: Record<string, string> = {
    none: 'Local, no sign-in',
    web_local: 'Local, no sign-in',
    static_token: 'Shared daemon token',
    bootstrap: 'Bootstrap token',
    insecure_readonly: 'Anonymous (read-only)',
    unauthenticated_private_network: 'Unauthenticated private network',
    trusted_proxy_absent: 'Proxy without account',
  }
  let connectionAccount = $derived(
    daemonSwitching || stale || reconnecting || loading || daemonError || credentialExpired
      ? '—'
      : snapshot.capabilities.account ||
          (snapshot.capabilities.auth_kind === undefined
            ? 'Not reported by hub'
            : actorlessConnectionLabels[snapshot.capabilities.auth_kind] || 'No account'),
  )

  let captureOpen = $state(false)
  let mobileNavigationOpen = $state(false)
  let detailBeside = $state(false)
  let creatingProject = $state(false)
  let projectNameDraft = $state('')
  let firstTaskSection = $state<HTMLElement>()
  const mediumScreen = new MediaQuery(MEDIA.medium)
  let linkFilters = $state(createKataLinkFilters('all'))
  let navigationGeneration = $state(0)
  const account = $derived(snapshot.capabilities.account)
  let viewer = $derived(attentionViewer(account))
  let daemonRoute = $derived(route.view === 'settings')
  let cronRoute = $derived(route.view === 'cron')
  let cronProjects = $derived(
    snapshot.catalog.map(({ project }) => ({
      id: project.id,
      uid: project.uid,
      name: project.name,
      // Any value but null pauses the project, as the daemon reads it.
      cronPaused: (project.metadata?.['cron.pause'] ?? null) !== null,
    })),
  )
  let settingsHost = $derived.by(() => {
    const remote = activeConnection && !activeConnection.local ? activeConnection.url : undefined
    const host = remote ? new URL(remote).hostname : globalThis.location?.hostname
    const omitOriginHost =
      (!activeConnection || activeConnection.local) &&
      snapshot.origin_stable &&
      omitRestartHost(new URL(snapshot.origin).hostname)
    return host && !omitRestartHost(host) && !omitOriginHost ? host : undefined
  })
  let accessAdministrationAvailable = $derived(
    snapshot.capabilities.access_admin === true &&
      !credentialExpired &&
      !stale &&
      !reconnecting &&
      !daemonError &&
      !daemonSwitching &&
      (!activeDaemonID || activeConnection?.local === true),
  )
  let credentialAuditAvailable = $derived(snapshot.capabilities.token_audit_read === true)
  // Settings stay through a brief loss of authority so drafts survive; saves
  // wait for canAdministerDaemon.
  let daemonSettingsAvailable = $derived(
    daemonSettingsSelected && snapshot.capabilities.daemon_settings === true,
  )
  // An unavailable section falls back to General without reading its data.
  let settingsSection = $derived.by<SettingsSectionID>(() => {
    const section = route.section ?? 'search'
    return (section === 'access' && !accessAdministrationAvailable && !credentialAuditAvailable) ||
      ((section === 'backups' || section === 'attachments') && !daemonSettingsAvailable)
      ? 'appearance'
      : section
  })
  let inboxProject = $derived(
    projection.projects.find((project) => project.metadata.role === 'inbox'),
  )
  let viewName = $derived(viewNameForRoute(route))
  let searchFilters = $derived(searchFiltersForRoute(route, viewName))
  // Where the last search edit moved to, so the box follows the requested
  // view while its snapshot is still loading.
  type SearchPlace = { view: AppRoute['view'] | undefined; projectUID: string | undefined }
  let searchTarget = $state<SearchPlace>()
  let filterRoute = $derived(
    requestedRoute &&
      requestedRoute.view !== 'settings' &&
      ((viewNameForRoute(requestedRoute) === viewName &&
        requestedRoute.projectUID === route.projectUID) ||
        (searchTarget &&
          requestedRoute.view === searchTarget.view &&
          requestedRoute.projectUID === searchTarget.projectUID))
      ? requestedRoute
      : route,
  )
  let inputFilters = $derived(searchFiltersForRoute(filterRoute, viewName))
  let filtered = $derived(
    Boolean(
      searchFilters.query.trim() ||
      route.filters.owner.length ||
      route.filters.label.length ||
      route.filters.relationship.length ||
      route.filters.status.length > 1 ||
      searchFilters.status !==
        (route.board ? 'all' : defaultKataTaskSearchFilters(viewName).status),
    ),
  )
  const listStatus = $derived(searchFilters.status)
  const listProject = $derived(route.projectUID)
  let currentView = $derived(
    projectKataWorkspaceView({
      view: viewName,
      filters: {
        ...defaultKataTaskSearchFilters(viewName),
        status: listStatus,
        scope: listProject ? { kind: 'project', project_uid: listProject } : { kind: 'all' },
      },
      snapshot: list,
      issues: list.issues,
      today,
      viewer,
    }),
  )
  let collectionView = $derived<KataCurrentView>({
    name: currentView.view,
    groups: currentView.groups,
    fetched_at: currentView.fetched_at,
  })
  let pendingQuery = $state('')
  let countedQuery = $state('')
  function submitSearch(query: string): void {
    query = query.trim()
    if (!query || query === countedQuery) return
    pendingQuery = query
  }
  $effect(() => {
    if (loading || stale) return
    const query = searchFilters.query.trim()
    if (query !== countedQuery) countedQuery = ''
    if (!pendingQuery || query !== pendingQuery) return
    if (currentView.groups.every((group) => group.issues.length === 0)) {
      countedQuery = pendingQuery
      onSearchEmpty?.()
    }
    pendingQuery = ''
  })
  let areas = $derived(deriveKataAreas(projection.projects))
  let selectedProject = $derived.by(() => {
    const scope = searchFilters.scope
    return scope.kind === 'project'
      ? projection.projects.find((project) => project.uid === scope.project_uid)
      : undefined
  })
  let boardRoute = $derived(route.board === true && !daemonRoute)
  const drawerOpen = $derived(boardRoute && !!route.issueUID)
  let boardIssues = $derived(
    selectedProject
      ? projection.issues.filter((issue) => issue.project_uid === selectedProject.uid)
      : projection.issues,
  )
  let projectView = $derived(Boolean(route.projectUID && !route.view))
  let defaultProjectUID = $derived(
    (projectView && !searchFilters.query.trim() ? selectedProject?.uid : undefined) ??
      inboxProject?.uid ??
      (projection.projects.length === 1 ? projection.projects[0]?.uid : undefined),
  )
  let selectedCommentUID = $state<string | undefined>()
  let returnComment = $state<{ issueUID: string; commentUID: string } | undefined>()
  let selectedIssueUID = $derived(route.issueUID ?? null)
  let scopedAuthority = $derived(snapshot.capabilities.scope !== undefined)
  let projectWideMutationAllowed = $derived(canMutate && !scopedAuthority)
  let childParent = $derived.by<ChildParent | undefined>(() => {
    const issue = projection.selected_detail?.issue
    if (!issue) return undefined
    return {
      projectID: issue.project_id,
      projectUID: issue.project_uid,
      issueUID: issue.uid,
    }
  })
  const controlID = $props.id()
  const newTaskReasonID = `${controlID}-new-task-reason`
  const createProjectReasonID = `${controlID}-create-project-reason`
  let writeBlockedReason = $derived(
    canMutate
      ? undefined
      : stale
        ? 'Editing is paused while workspace data may be out of date.'
        : readOnly || !snapshot.capabilities.writable
          ? 'This credential is read-only.'
          : 'Changes are paused while Kata connects.',
  )
  let pendingReason = $derived(
    mutationPending ? 'Wait for the current change to finish.' : undefined,
  )
  let newTaskBlockedReason = $derived(
    writeBlockedReason ??
      (scopedAuthority && childParent === undefined
        ? 'Open a task first. This credential can only add subtasks.'
        : pendingReason),
  )
  let projectCreationBlockedReason = $derived(
    writeBlockedReason ??
      (scopedAuthority ? 'This credential cannot create projects.' : pendingReason),
  )
  // Folders belong to the machine serving this page, so only its owner-local
  // session browses them; remote daemons and token sessions never do.
  let repositoryLinkAvailable = $derived(
    repositoryLinkingAllowed &&
      snapshot.capabilities.auth_kind === 'web_local' &&
      (!activeDaemonID || activeConnection?.local === true) &&
      !daemons.some((daemon) => daemon.default && daemon.local !== true) &&
      onListFolders !== undefined &&
      onLinkRepository !== undefined,
  )
  let addRepositoryOpen = $state(false)
  let linkWarning = $state<{ projectUID: string; message: string }>()

  let boardView = $state<{ foldableParents: () => string[] }>()
  const boardParents = $derived(new Set(boardView?.foldableParents()))
  const boardExpanded = $derived(
    !preferences.collapsedBoardParents.some((uid) => boardParents.has(uid)),
  )

  function toggleAllBoardParents(): void {
    const saved = preferences.collapsedBoardParents
    onPreferencesChange({
      ...preferences,
      collapsedBoardParents: boardExpanded
        ? [...saved, ...boardParents]
        : saved.filter((uid) => !boardParents.has(uid)),
    })
  }

  function toggleBoardFold(
    key: 'collapsedBoardColumns' | 'collapsedBoardParents',
    id: string,
  ): void {
    const collapsed = preferences[key]
    onPreferencesChange({
      ...preferences,
      [key]: collapsed.includes(id) ? collapsed.filter((item) => item !== id) : [...collapsed, id],
    })
  }

  function navigate(next: AppRoute): void {
    const query = (next.filters.text ?? '').trim()
    if (query !== countedQuery) countedQuery = ''
    if (query !== pendingQuery) pendingQuery = ''
    navigationGeneration += 1
    void onNavigate(next)
  }

  // Closing the drawer drops the form it showed, as unmounting its sidebar did.
  function closeNavigation(): void {
    if (!mobileNavigationOpen) return
    mobileNavigationOpen = false
    creatingProject = false
  }

  $effect(() => {
    if (!mediumScreen.current) closeNavigation()
  })

  function openView(name: KataTaskViewName): void {
    closeNavigation()
    navigate({
      kind: 'kata',
      view: systemViewName(name),
      graph: false,
      // The board spans a project or all open work, not the dated system views.
      ...(route.board && name === 'all' ? { board: true as const } : {}),
      filters: emptyShareableFilters(),
    })
  }

  function openProject(projectUID: string): void {
    closeNavigation()
    navigate({
      kind: 'kata',
      projectUID,
      graph: false,
      ...(route.board ? { board: true as const } : {}),
      filters: emptyShareableFilters(),
    })
  }

  function openSettings(): void {
    closeNavigation()
    navigate({
      kind: 'kata',
      view: 'settings',
      graph: false,
      filters: emptyShareableFilters(),
    })
  }

  function openCron(): void {
    closeNavigation()
    navigateCron(defaultCronRoute())
  }

  function navigateCron(cron: CronRouteState): void {
    navigate({ kind: 'kata', view: 'cron', cron, graph: false, filters: emptyShareableFilters() })
  }

  function openCronIssue(projectUID: string, issueUID: string): void {
    navigate({
      kind: 'kata',
      projectUID,
      issueUID,
      graph: false,
      filters: emptyShareableFilters(),
    })
  }

  // Keep the selected section in the Settings address.
  function openSettingsSection(section: SettingsSectionID): void {
    if (
      section === settingsSection &&
      route.view === 'settings' &&
      (route.section ?? 'search') === section
    )
      return
    navigate({
      kind: 'kata',
      view: 'settings',
      section,
      graph: false,
      filters: emptyShareableFilters(),
    })
  }

  function loopbackHost(host: string): boolean {
    return host === 'localhost' || host === '[::1]' || /^127\./.test(host)
  }

  function omitRestartHost(host: string): boolean {
    return loopbackHost(host) || host.endsWith('.invalid')
  }

  // The landing route has no view and means Inbox, but adding a scope or issue
  // to it would read as All Open. Pin Inbox so these moves stay in Inbox.
  function withResolvedView(current: AppRoute): AppRoute {
    if (current.view || viewName !== 'inbox') return current
    return { ...current, view: 'inbox' }
  }

  // A card added on the board is open, ready, unowned, unlabelled and
  // unlinked, so a Closed-only status filter, or any owner, label, or
  // relationship filter, hides it, and so does a search its title does not
  // match.
  function filtersHideNewCard(filters: ShareableFilters, title: string): boolean {
    const words = filters.text?.split(/\s+/) ?? []
    const foldedTitle = foldText(title)
    return (
      (filters.status.length > 0 && filters.status.every((status) => status === 'closed')) ||
      filters.owner.length > 0 ||
      filters.label.length > 0 ||
      filters.relationship.length > 0 ||
      words.some((word) => !foldedTitle.includes(foldText(word)))
    )
  }

  // Back to the board's defaults: every status and no other filter, so the
  // card just added shows.
  function clearCardFilters(): void {
    navigate({ ...route, filters: { status: [], owner: [], label: [], relationship: [] } })
  }

  // Open tasks an issue blocks, from every link the snapshot holds for the
  // collection: a link is kept when either end is shown, so dependents the
  // filters hide still count.
  function openDependents(uid: string): number {
    return (snapshot.collection_links ?? []).filter(
      (link) => link.type === 'blocks' && link.from_issue_uid === uid && link.to_status === 'open',
    ).length
  }

  function updateFilters(
    filters: KataTaskSearchFilters,
    changed: keyof KataTaskSearchFilters,
  ): void {
    const shareable = shareableFilters(filters, viewName, changed)
    if (changed === 'query' && snapshot.capabilities.search_by_meaning && moveSearch(shareable))
      return
    if (filters.scope.kind === 'project') {
      navigate({
        ...withResolvedView(filterRoute),
        projectUID: filters.scope.project_uid,
        filters: shareable,
      })
      return
    }
    const next = { ...filterRoute, filters: shareable }
    delete next.projectUID
    navigate(next)
  }

  // Search by meaning covers every project, so starting a search moves to all
  // open work across projects.
  function moveSearch(shareable: ShareableFilters): boolean {
    if (filterRoute.filters.text || !shareable.text) return false
    const next: AppRoute = { ...filterRoute, view: 'all-open', graph: false, filters: shareable }
    delete next.projectUID
    // Logbook lists closed tasks only until a status is chosen.
    if (viewNameForRoute(filterRoute) === 'logbook' && shareable.status.length === 0)
      next.filters = { ...shareable, status: ['all'] }
    searchTarget = { view: next.view, projectUID: next.projectUID }
    navigate(next)
    return true
  }

  function issueRoute(issueUID: string): AppRoute {
    const next: AppRoute = { ...withResolvedView(filterRoute), issueUID, graph: false }
    if (next.view === 'settings' || next.view === 'cron') next.view = 'all-open'
    // A short link names the task it opened, so a route for another task drops it.
    delete next.link
    return next
  }

  function selectIssue(issueUID: string): void {
    statusRequest = null
    navigate(issueRoute(issueUID))
  }

  // The link opens the same view of the task on the selected daemon, in a plain click or a new tab.
  function matchHref(issueUID: string): string {
    const fragment = [
      ...(activeDaemonID ? [`daemon=${encodeURIComponent(activeDaemonID)}`] : []),
      ...(directDaemonTarget ? ['direct=1'] : []),
    ].join('&')
    const path = serializeRoute(issueRoute(issueUID))
    return fragment ? `${path}#${fragment}` : path
  }

  let statusRequest = $state<{ uid: string; generation: number } | null>(null)
  let statusRequestGeneration = 0

  $effect(() => {
    if (!canMutate || (requestedRoute && requestedRoute.issueUID !== statusRequest?.uid))
      statusRequest = null
  })

  function openGraph(issueUID: string): void {
    const next: AppRoute = {
      ...withResolvedView(filterRoute),
      issueUID,
      graph: true,
    }
    delete next.board
    navigate(next)
  }

  function closeIssueDrawer(): void {
    const next = { ...route }
    delete next.issueUID
    navigate(next)
  }

  function setLayout(layout: string): void {
    const next: AppRoute = { ...route, graph: false }
    if (layout === 'board') {
      next.board = true
      // The board covers a project or all open work; dated views fall back to All Open.
      if (next.view && next.view !== 'all-open' && !next.projectUID) next.view = 'all-open'
      else if (next.view && next.projectUID) delete next.view
    } else {
      delete next.board
    }
    // Status filters mean different defaults in each layout.
    navigate({ ...next, filters: { ...next.filters, status: [] } })
  }

  function closeGraph(): void {
    if (!route.issueUID) return
    navigate({ ...route, graph: false })
  }

  function toggleSplitDirection(): void {
    onPreferencesChange({
      ...preferences,
      splitDirection: preferences.splitDirection === 'vertical' ? 'horizontal' : 'vertical',
    })
  }

  function setSplitDirection(direction: 'horizontal' | 'vertical'): void {
    onPreferencesChange({ ...preferences, splitDirection: direction })
  }

  // A drag shows its width at once and saves it when the pointer lets go.
  let sidebarDragWidth = $state<number | null>(null)
  let sidebarWidth = $derived(sidebarDragWidth ?? preferences.sidebarWidth)
  let sidebarResizeStart = 0

  function sidebarWidthAfter(event: SplitResizeEvent): number {
    return Math.max(minSidebarWidth, Math.min(maxSidebarWidth, sidebarResizeStart + event.delta))
  }

  function finishSidebarResize(event: SplitResizeEvent): void {
    onPreferencesChange({ ...preferences, sidebarWidth: sidebarWidthAfter(event) })
    sidebarDragWidth = null
  }

  // The toggle a person pressed disappears, so focus moves to the one that replaces it.
  let navigationElement = $state<HTMLDivElement | null>(null)
  let sidebarToggleFocus = $state<boolean | null>(null)

  function setSidebarCollapsed(collapsed: boolean): void {
    sidebarToggleFocus = collapsed
    onPreferencesChange({ ...preferences, sidebarCollapsed: collapsed })
  }

  $effect(() => {
    if (sidebarToggleFocus === null || preferences.sidebarCollapsed !== sidebarToggleFocus) return
    const pane = sidebarToggleFocus ? '.navigation-strip' : '.navigation-pane'
    navigationElement?.querySelector<HTMLElement>(`${pane} .kit-sidebar-toggle`)?.focus()
    sidebarToggleFocus = null
  })

  function resizeSplit(size: number): void {
    if (route.graph) graphSize = size
    else onPreferencesChange({ ...preferences, splitSize: size })
  }

  let graphSize = $state<number | null>(null)
  $effect(() => {
    if (!route.graph) graphSize = null
  })
  $effect(() => {
    void detailBeside
    graphSize = null
  })

  let githubRepository = $state('')
  let importing = $state(false)
  let githubError = $state('')
  $effect(() => {
    void draftFenceGeneration
    githubRepository = ''
    githubError = ''
  })
  // Unsaved descriptions, comments, titles, completion notes, and new tasks
  // outlive a task view, a reload, and a sign-in renewal; another account never
  // sees them. Without a reported account, any sign-in with the shared token
  // does, and otherwise only the same login. A remote daemon reports its
  // configured token's account, so there both must match. After a renewal, the
  // composer blocks posting a kept comment until it's edited.
  const taskDrafts = new TaskDrafts(
    // Installations mounted under other paths on this address share tab storage.
    () => [applicationRoutePath(), activeDaemonID ?? 'direct'],
    () => {
      const account = snapshot.capabilities.account
      return daemons.find((daemon) => daemon.id === activeDaemonID)?.local === false
        ? JSON.stringify([account, loadLoginID()])
        : // Account names are never blank, so ' ' can stand for the shared token.
          account || (snapshot.capabilities.auth_kind === 'static_token' ? ' ' : loadLoginID())
    },
  )
  // New task keeps its text through a restart or sign-in renewal, open if it was open.
  const keptTask = untrack(() => taskDrafts.form('task'))
  let captureDraft = $state(keptTask?.text ?? '')
  let captureProjectUID = $state(keptTask?.projectUID)
  if (keptTask && !keptTask.dismissed) captureOpen = true
  // A kept draft keeps its parent task, or none, whatever credential it returns to.
  let captureParent = $state(keptTask?.parent)
  let unsentTask = $derived(
    captureDraft
      ? {
          text: captureDraft,
          projectUID: captureProjectUID ?? defaultProjectUID,
          parent: captureParent,
          dismissed: !captureOpen,
        }
      : undefined,
  )
  $effect(() => {
    const task = unsentTask
    untrack(() => taskDrafts.keepForm('task', '', task))
  })

  let firstDraft = $state('')
  let workspaceEmpty = $derived(
    snapshot.catalog.every(({ stats }) => (stats?.Open ?? 0) + (stats?.Closed ?? 0) === 0),
  )
  let emptyInbox = $derived(
    !route.projectUID &&
      !route.filters.status.length &&
      !route.filters.owner.length &&
      !route.filters.label.length &&
      !route.filters.relationship.length &&
      !route.filters.text?.trim() &&
      currentView.groups.every((group) => group.issues.length === 0),
  )
  let firstRun = $derived(
    viewName === 'inbox' &&
      !readOnly &&
      snapshot.capabilities.writable &&
      !scopedAuthority &&
      (((!loading || canMutate) && emptyInbox) || firstDraft.trim() !== ''),
  )
  // Kept like the New task dialog's text, for each server.
  $effect(() => {
    void activeDaemonID
    firstDraft = untrack(() => taskDrafts.form('task', 'first'))?.text ?? ''
  })
  $effect(() => {
    const draft = firstDraft
    untrack(() => taskDrafts.keepForm('task', 'first', draft ? { text: draft } : undefined))
  })

  async function importGitHub(): Promise<void> {
    githubError = ''
    importing = true
    const generation = draftFenceGeneration
    try {
      await onImportGitHub(githubRepository.trim()).finally(() => (importing = false))
    } catch (error) {
      if (generation === draftFenceGeneration)
        githubError = error instanceof Error ? error.message : 'Could not import GitHub issues.'
    }
  }

  async function writeFirstTask(
    title: string,
    _projectUID?: string,
    forceNew?: boolean,
  ): Promise<void> {
    const created = inboxProject ? undefined : (await onCreateProject('Inbox', true)).project
    await onCreateIssue(title, undefined, created, forceNew)
    // This shell may be gone by now; an added task must not return as unsent.
    taskDrafts.saved('task', 'first', title)
  }

  async function beginNewTask(): Promise<void> {
    if (newTaskBlockedReason) return
    closeNavigation()
    if (!captureDraft) {
      captureParent = scopedAuthority ? childParent : undefined
      // Text typed for one project must not move to the next one opened.
      captureProjectUID = defaultProjectUID
    }
    if (!scopedAuthority && projection.projects.length === 0) {
      // A task needs no project: the Inbox's first-task field saves it there.
      openView('inbox')
      await tick()
      firstTaskSection?.querySelector('input')?.focus()
      return
    }
    captureOpen = true
  }

  function beginProjectCreation(): void {
    if (projectCreationBlockedReason) return
    if (mediumScreen.current) mobileNavigationOpen = true
    else if (preferences.sidebarCollapsed)
      onPreferencesChange({ ...preferences, sidebarCollapsed: false })
    creatingProject = true
  }

  function openAddRepository(): void {
    if (projectCreationBlockedReason || !repositoryLinkAvailable) return
    closeNavigation()
    linkWarning = undefined
    addRepositoryOpen = true
  }

  async function linkRepository(path: string, name: string | undefined): Promise<void> {
    if (!onLinkRepository) return
    const { projectUID, warning } = await onLinkRepository(path, name)
    linkWarning = warning ? { projectUID, message: warning } : undefined
    addRepositoryOpen = false
    openProject(projectUID)
  }

  async function submitCapture(
    title: string,
    projectUID?: string,
    forceNew?: boolean,
  ): Promise<void> {
    await (captureParent
      ? onCreateIssue(title, captureParent, undefined, forceNew)
      : onCreateIssue(title, undefined, projectUID, forceNew))
    taskDrafts.saved('task', '', title)
  }

  function viewNameForRoute(current: AppRoute): KataTaskViewName {
    if (current.view === 'settings' || current.view === 'cron') return 'all'
    // The board spans a project or all open work, never a dated system view.
    if (current.board) return 'all'
    if (current.view) return current.view === 'all-open' ? 'all' : current.view
    return current.projectUID || current.issueUID ? 'all' : 'inbox'
  }

  function systemViewName(name: KataTaskViewName): SystemView {
    return name === 'all' ? 'all-open' : name
  }

  function searchFiltersForRoute(
    current: AppRoute,
    currentView: KataTaskViewName,
  ): KataTaskSearchFilters {
    const defaults = defaultKataTaskSearchFilters(currentView)
    if (current.board) defaults.status = 'all'
    return {
      scope: current.projectUID
        ? { kind: 'project', project_uid: current.projectUID }
        : { kind: 'all' },
      status: statusFilter(current.filters.status, defaults.status),
      owner: current.filters.owner.length === 1 ? current.filters.owner[0]! : '',
      label: current.filters.label.length === 1 ? current.filters.label[0]! : '',
      query: current.filters.text ?? '',
      relationships: [...current.filters.relationship],
    }
  }

  function statusFilter(
    values: readonly string[],
    fallback: KataTaskStatusFilter,
  ): KataTaskStatusFilter {
    if (values.length !== 1) return values.length === 0 ? fallback : 'all'
    const value = values[0]
    return value === 'open' || value === 'ready' || value === 'closed' || value === 'all'
      ? value
      : 'all'
  }

  function shareableFilters(
    filters: KataTaskSearchFilters,
    currentView: KataTaskViewName,
    changed: keyof KataTaskSearchFilters,
  ): ShareableFilters {
    const defaultStatus = route.board ? 'all' : defaultKataTaskSearchFilters(currentView).status
    const result: ShareableFilters = {
      status:
        changed === 'status'
          ? filters.status === defaultStatus
            ? []
            : [filters.status]
          : [...filterRoute.filters.status],
      owner:
        changed === 'owner'
          ? filters.owner.trim()
            ? [filters.owner.trim()]
            : []
          : [...filterRoute.filters.owner],
      label:
        changed === 'label'
          ? filters.label.trim()
            ? [filters.label.trim()]
            : []
          : [...filterRoute.filters.label],
      relationship: [...(filters.relationships ?? [])],
    }
    if (filters.query.trim()) result.text = filters.query.trim()
    return result
  }

  function emptyShareableFilters(): ShareableFilters {
    return { status: [], owner: [], label: [], relationship: [] }
  }

  function scopeLabel(): string {
    if (selectedProject) return selectedProject.name
    // Its Closed column holds closed tasks, so "All open" would be wrong.
    if (boardRoute) return 'All tasks'
    return viewLabel()
  }

  function viewLabel(): string {
    return (
      [
        { name: 'inbox', label: 'Inbox' },
        { name: 'today', label: 'Today' },
        { name: 'delegated', label: 'Delegated' },
        { name: 'scheduled', label: 'Scheduled' },
        { name: 'attention', label: 'Needs attention' },
        { name: 'all', label: 'All open' },
        { name: 'logbook', label: 'Logbook' },
      ].find((view) => view.name === viewName)?.label ?? 'Kata'
    )
  }

  function tabTitle(): string {
    if (route.view === 'settings') return 'Settings'
    if (route.view === 'cron') return 'Cron'
    if (route.issueUID) {
      if (projection.selected_state === 'archived') return `Archived issue ${route.issueUID}`
      if (projection.selected_state === 'missing') return `Issue unavailable ${route.issueUID}`
      const issue = projection.selected_detail?.issue
      if (issue?.uid === route.issueUID) return `${issue.title} (${issue.qualified_id})`
      return 'Issue'
    }
    if (selectedProject && viewName !== 'all') return `${viewLabel()} · ${selectedProject.name}`
    return scopeLabel()
  }
</script>

<svelte:head>
  <title>{tabTitle()} · Kata</title>
</svelte:head>

{#snippet newTaskButton()}
  <!-- aria-disabled keeps the blocked button focusable so keyboard users reach its reason. -->
  <button
    type="button"
    class="quiet-button header-action"
    aria-disabled={newTaskBlockedReason ? 'true' : undefined}
    aria-describedby={newTaskBlockedReason ? newTaskReasonID : undefined}
    title={newTaskBlockedReason ? undefined : 'New task'}
    onclick={beginNewTask}
  >
    <PlusIcon size={16} aria-hidden="true" />
    <span class="kit-sr-only">New task</span>
  </button>
{/snippet}

{#snippet createProjectButton()}
  <!-- aria-disabled keeps the blocked button focusable so keyboard users reach its reason. -->
  <button
    type="button"
    class="accent-button outline-button"
    aria-disabled={projectCreationBlockedReason ? 'true' : undefined}
    aria-describedby={projectCreationBlockedReason ? createProjectReasonID : undefined}
    onclick={() => beginProjectCreation()}
  >
    New project
  </button>
{/snippet}

{#snippet firstTask()}
  <EmptyState
    title={workspaceEmpty ? 'Your Inbox is empty' : ''}
    align="top"
    class={workspaceEmpty ? 'no-projects first-run workspace-empty' : 'no-projects first-run'}
  >
    <div class="first-run-actions">
      {#if workspaceEmpty}<p class="first-run-description">
          Kata tracks tasks and handoffs for you and your coding agents.
        </p>{/if}
      <!-- One QuickCapture instance across the empty and filled states keeps a draft's focus. -->
      <div class={['first-run-paths', { setup: workspaceEmpty }]}>
        <section
          bind:this={firstTaskSection}
          class="first-run-path"
          aria-labelledby={workspaceEmpty ? 'first-run-task-title' : undefined}
        >
          {#if workspaceEmpty}<h3 id="first-run-task-title">Add a task</h3>{/if}
          <QuickCapture
            open
            inline
            bind:draft={firstDraft}
            {mutationMessage}
            disabled={mutationPending || writeBlockedReason !== undefined}
            {draftFenceGeneration}
            onClose={() => {}}
            onSubmit={writeFirstTask}
            taskHref={matchHref}
            onOpenIssue={selectIssue}
          />
          {#if workspaceEmpty}<p>Press Enter to save. You can sort it into a project later.</p>{/if}
        </section>
        {#if workspaceEmpty && (repositoryLinkAvailable || localDaemon)}
          <section class="first-run-path" aria-labelledby="first-run-repository-title">
            <h3 id="first-run-repository-title">Link a Git repository</h3>
            {#if repositoryLinkAvailable}
              <div>{@render addRepositoryAction()}</div>
              <p>Pick the repository's folder. Coding agents working there share its task list.</p>
            {:else}
              <CopyCommand command="kata init" label="kata init" ariaLabel="Copy kata init" />
              <p>
                Run it in the repository's folder. Coding agents working there share its task list.
              </p>
            {/if}
          </section>
        {/if}
      </div>
      {#if workspaceEmpty || !activeDaemonID || activeConnection?.local === true}
        <div class="first-run-options">
          {#if workspaceEmpty}
            <div class="first-run-option">
              <ListIcon size={16} />
              <div class="first-run-option-copy">
                <div>Show me around</div>
                <span>Adds a short Getting started project you can work through</span>
              </div>
              <Button
                size="sm"
                label="Add"
                disabled={mutationPending || writeBlockedReason !== undefined}
                onclick={() => void onShowAround()}
              />
            </div>
          {/if}
          {#if !activeDaemonID || activeConnection?.local === true}
            <div class="first-run-option github-import">
              <svg aria-hidden="true" width="16" height="16" viewBox="0 0 16 16" fill="currentColor"
                ><path
                  d="M8 0a8 8 0 0 0-2.53 15.59c.4.07.55-.17.55-.38v-1.36c-2.23.48-2.7-.94-2.7-.94-.36-.92-.89-1.16-.89-1.16-.73-.5.06-.49.06-.49.8.06 1.22.82 1.22.82.71 1.21 1.87.86 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.58.82-2.14-.08-.2-.36-1.02.08-2.11 0 0 .67-.21 2.2.82A7.65 7.65 0 0 1 8 4.02c.68 0 1.36.09 2 .27 1.52-1.03 2.19-.82 2.19-.82.44 1.09.16 1.91.08 2.11.51.56.82 1.27.82 2.14 0 3.07-1.87 3.75-3.65 3.95.29.25.54.74.54 1.49v2.05c0 .21.15.46.55.38A8 8 0 0 0 8 0Z"
                /></svg
              >
              <div class="first-run-option-copy">
                <div class="github-import-title">Bring in GitHub issues</div>
                <span>Uses your GitHub CLI sign-in; the Inbox shows the open ones</span>
                <form
                  onsubmit={(event) => {
                    event.preventDefault()
                    void importGitHub()
                  }}
                >
                  <input
                    aria-label="GitHub repository"
                    placeholder="dana/site"
                    bind:value={githubRepository}
                    disabled={mutationPending || importing}
                  />
                  <Button
                    size="sm"
                    label="Bring in"
                    type="submit"
                    busy={importing}
                    disabled={mutationPending || !githubRepository.trim()}
                  />
                </form>
                {#if githubError}
                  <div class="github-import-alert">
                    <p role="alert">{githubError}</p>
                    <Button
                      size="sm"
                      label="Dismiss"
                      disabled={mutationPending}
                      onclick={() => (githubError = '')}
                    />
                  </div>
                {/if}
              </div>
            </div>
          {/if}
        </div>
      {/if}
      {#if workspaceEmpty && localDaemon}<AgentSetupPrompt />{/if}
    </div>
  </EmptyState>
{/snippet}

{#snippet blankEmpty()}{/snippet}

{#snippet addRepositoryButton()}
  <button
    type="button"
    class="accent-button"
    aria-disabled={projectCreationBlockedReason ? 'true' : undefined}
    aria-describedby={projectCreationBlockedReason ? createProjectReasonID : undefined}
    onclick={openAddRepository}
  >
    Add repository
  </button>
{/snippet}
{#snippet addRepositoryAction()}
  {#if projectCreationBlockedReason}
    <Tooltip text={projectCreationBlockedReason}>
      {@render addRepositoryButton()}
    </Tooltip>
  {:else}
    {@render addRepositoryButton()}
  {/if}
{/snippet}
{#snippet noProjects()}
  <EmptyState title="No projects yet" class="no-projects">
    {#if projectCreationBlockedReason}
      <Tooltip text={projectCreationBlockedReason}>
        {@render createProjectButton()}
      </Tooltip>
    {:else}
      {@render createProjectButton()}
    {/if}
    {#if repositoryLinkAvailable}{@render addRepositoryAction()}{/if}
  </EmptyState>
{/snippet}

{#snippet navigationSidebar(collapsible: boolean)}
  <Sidebar
    {partial}
    {areas}
    currentView={{
      name: currentView.view,
      groups: currentView.groups,
      fetched_at: currentView.fetched_at,
    }}
    {searchFilters}
    {projectCreationBlockedReason}
    bind:creatingProject
    bind:createDraft={projectNameDraft}
    {draftFenceGeneration}
    settingsActive={daemonRoute}
    cronActive={cronRoute}
    onOpenSettings={openSettings}
    onOpenCron={scopedAuthority ? undefined : openCron}
    onOpenView={openView}
    onOpenProject={openProject}
    {onCreateProject}
    onAddRepository={repositoryLinkAvailable ? openAddRepository : undefined}
  >
    {#snippet header()}
      <div class="header-server">
        {#if daemons.length > 0}
          <KataDaemonSwitcher
            {daemons}
            account={connectionAccount}
            credential={connectionStatus === 'Connected' ? undefined : connectionStatus}
            activeId={activeDaemonID}
            activeStatusLabel={daemonError ?? (reconnecting ? 'Reconnecting…' : undefined)}
            activeStatusTone={daemonError ? 'error' : undefined}
            disabled={daemonSwitching || mutationPending}
            onSelect={onSelectDaemon}
            onOpen={onOpenDaemon}
          />
        {:else}
          <strong>Kata</strong>
          {#if daemonError || reconnecting}<span class="daemon-fallback-status" role="status"
              >{daemonError ?? 'Reconnecting…'}</span
            >{/if}
        {/if}
      </div>
      <div class="header-task">
        {#if newTaskBlockedReason}
          <Tooltip text={newTaskBlockedReason}>{@render newTaskButton()}</Tooltip>
        {:else}
          {@render newTaskButton()}
        {/if}
        {#if collapsible}
          <SidebarToggle state="expanded" onclick={() => setSidebarCollapsed(true)} />
        {/if}
      </div>
    {/snippet}
  </Sidebar>
{/snippet}

{#snippet mutationNotice(message: string)}
  <Notice
    class="mutation-message"
    variant="inline"
    tone="error"
    {message}
    actionLabel="Dismiss"
    onaction={() => onDismissMutationMessage?.()}
  />
{/snippet}

<section class="kata-feature" aria-label="Kata workspace">
  {#if newTaskBlockedReason}
    <span id={newTaskReasonID} class="kit-sr-only">{newTaskBlockedReason}</span>
  {/if}
  {#if projectCreationBlockedReason}
    <span id={createProjectReasonID} class="kit-sr-only">{projectCreationBlockedReason}</span>
  {/if}
  {#if connectionStatus !== 'Connected'}
    <div class="active-connection" role="status" aria-label="Active connection">
      <span
        >Hub: <strong>{activeDaemonID ?? (globalThis.location?.host || 'Local daemon')}</strong
        ></span
      >
      <span>Account: <strong>{connectionAccount}</strong></span>
      <span>Credential: <strong>{connectionStatus}</strong></span>
      {#if stale}
        <span>Workspace data may be out of date. Editing is paused.</span>
      {/if}
      {#if connectionStatus === 'Connection unavailable' || (stale && connectionStatus === 'Reconnecting')}
        <Button
          size="sm"
          label="Retry"
          disabled={loading}
          onclick={() => void onRetryConnection()}
        />
      {/if}
    </div>
  {/if}
  <div class="mobile-navigation-trigger">
    <TopBar ariaLabel="Kata workspace">
      {#snippet left()}
        <IconButton
          ariaLabel="Open navigation"
          onclick={() => {
            mobileNavigationOpen = true
          }}><MenuIcon size={18} /></IconButton
        >
        <strong>{daemonRoute ? 'Settings' : cronRoute ? 'Cron' : scopeLabel()}</strong>
      {/snippet}
      {#snippet right()}
        {#if mediumScreen.current}
          {#if newTaskBlockedReason}
            <Tooltip text={newTaskBlockedReason}>{@render newTaskButton()}</Tooltip>
          {:else}
            {@render newTaskButton()}
          {/if}
        {/if}
      {/snippet}
    </TopBar>
  </div>
  <!-- In the page flow, so the message never covers a control. -->
  {#if mutationMessage && !captureOpen && !drawerOpen && (settingsSection !== 'access' || !daemonRoute || !onAccessMutation)}
    {@render mutationNotice(mutationMessage)}
  {/if}
  <div class="kata-layout" aria-busy={loading}>
    <div class="desktop-navigation" bind:this={navigationElement}>
      <!-- Hidden rather than unmounted, so collapsing keeps the sidebar's own state. -->
      <div
        class="navigation-pane"
        hidden={preferences.sidebarCollapsed}
        style:width={`${sidebarWidth}px`}
      >
        {@render navigationSidebar(true)}
      </div>
      {#if preferences.sidebarCollapsed}
        <div class="navigation-strip">
          <SidebarToggle
            state="collapsed"
            class="kit-sidebar-toggle--compact"
            onclick={() => setSidebarCollapsed(false)}
          />
        </div>
      {:else}
        <SplitResizeHandle
          ariaLabel="Resize sidebar"
          orientation="horizontal"
          ariaValueMin={minSidebarWidth}
          ariaValueMax={maxSidebarWidth}
          ariaValueNow={sidebarWidth}
          onResizeStart={() => (sidebarResizeStart = sidebarWidth)}
          onResize={(event) => (sidebarDragWidth = sidebarWidthAfter(event))}
          onResizeEnd={finishSidebarResize}
        />
      {/if}
    </div>
    <div class="kata-main">
      {#snippet daemonSettings(part: 'general' | 'backups')}
        {#if daemonSettingsAvailable}
          {#key `${activeDaemonID ?? 'direct'}:${draftFenceGeneration}`}
            <DaemonSettings
              {part}
              postFetch={searchSettingsPostFetch}
              authorized={canAdministerDaemon}
              onSaved={onDaemonSettingsSaved}
            />
          {/key}
        {/if}
      {/snippet}
      {#if cronRoute && scopedAuthority}
        <EmptyState align="top" title="This credential can't read cron" />
      {:else if cronRoute}
        {#key `${activeDaemonID ?? 'direct'}:${draftFenceGeneration}`}
          <CronPage
            route={route.cron ?? defaultCronRoute()}
            projects={cronProjects}
            onRoute={navigateCron}
            onOpenIssue={openCronIssue}
          />
        {/key}
      {:else if daemonRoute}
        <SettingsView
          active={settingsSection}
          theme={preferences.theme}
          onThemeChange={(theme: Preferences['theme']) =>
            onPreferencesChange({ ...preferences, theme })}
          credentialsAvailable={credentialAuditAvailable}
          accessAvailable={accessAdministrationAvailable}
          backupsAvailable={daemonSettingsAvailable}
          onSelect={openSettingsSection}
        >
          {#snippet general()}{@render daemonSettings('general')}{/snippet}
          {#snippet backups()}{@render daemonSettings('backups')}{/snippet}
          {#snippet attachments()}
            {#key `${activeDaemonID ?? 'direct'}:${draftFenceGeneration}`}
              <DocbankSettings
                part="settings"
                postFetch={searchSettingsPostFetch}
                authorized={canAdministerDaemon}
                onSaved={onDaemonSettingsSaved}
              />
            {/key}
          {/snippet}
          {#snippet search()}
            {#key activeDaemonID ?? 'direct'}
              <SearchSettings
                postFetch={searchSettingsPostFetch}
                {canAdministerDaemon}
                writable={!readOnly && snapshot.capabilities.writable}
                remoteHost={settingsHost}
              />
            {/key}
          {/snippet}
          {#snippet accessNotice()}
            {#if mutationMessage && !captureOpen && onAccessMutation}
              {@render mutationNotice(mutationMessage)}
            {/if}
          {/snippet}
          {#snippet credentials()}
            {#key activeDaemonID ?? 'direct'}
              <CredentialAudit
                tokens={credentialTokens}
                loading={credentialLoading}
                error={credentialError}
                onRefresh={onRefreshCredentials}
                pending={mutationPending}
                sharedToken={snapshot.capabilities.auth_kind === 'static_token'}
                bootstrap={snapshot.capabilities.auth_kind === 'bootstrap'}
                postFetch={searchSettingsPostFetch}
                {issuedToken}
                onIssued={(
                  (daemonID, account) => (token: string) =>
                    onIssued?.(token, daemonID, account)
                )(activeDaemonID, snapshot.capabilities.account)}
                {onDismissIssued}
                onMutation={accessAdministrationAvailable ? onAccessMutation : undefined}
              />
            {/key}
          {/snippet}
          {#snippet access()}
            {#if onAccessMutation}
              {#key `${activeDaemonID ?? 'direct'}:${draftFenceGeneration}`}
                <AccessManagement
                  projects={snapshot.catalog}
                  pending={mutationPending || loading || !accessAdministrationAvailable}
                  onMutation={onAccessMutation}
                />
              {/key}
            {/if}
          {/snippet}
        </SettingsView>
      {:else if boardRoute}
        {@render boardPane()}
      {:else}
        <SplitLayout
          orientation={preferences.splitDirection}
          primarySize={route.graph ? graphSize : preferences.splitSize}
          defaultShare={route.graph ? 2 / 3 : undefined}
          minPrimary={preferences.splitDirection === 'vertical' ? 220 : 320}
          minSecondary={preferences.splitDirection === 'vertical' ? 220 : 360}
          responsiveBreakpoint={700}
          ariaLabel="Resize Kata panes"
          onResize={resizeSplit}
          bind:secondaryBeside={detailBeside}
          primary={listPane}
          secondary={route.issueUID ? detailPane : undefined}
        />
      {/if}
    </div>
  </div>
  {#if repositoryLinkAvailable && onListFolders}
    {#key draftFenceGeneration}
      <AddRepositoryDialog
        open={addRepositoryOpen}
        projects={projection.projects}
        {onListFolders}
        onLink={linkRepository}
        onClose={() => (addRepositoryOpen = false)}
      />
    {/key}
  {/if}
</section>

{#if drawerOpen}
  <DetailDrawer
    title={projection.selected_detail?.issue.title ?? 'Issue'}
    ariaLabel="Issue detail"
    width="min(780px, 100vw)"
    onclose={closeIssueDrawer}
  >
    <div class="drawer-detail">
      {#if mutationMessage && !captureOpen}
        {@render mutationNotice(mutationMessage)}
      {/if}
      {@render detailPane()}
    </div>
  </DetailDrawer>
{/if}

{#if mobileNavigationOpen}
  <DetailDrawer title="Navigation" width="min(320px, calc(100vw - 40px))" onclose={closeNavigation}>
    {@render navigationSidebar(false)}
  </DetailDrawer>
{/if}

{#snippet paneDirection()}
  <IconButton
    ariaLabel={preferences.splitDirection === 'vertical'
      ? 'Switch to side-by-side layout'
      : 'Switch to stacked layout'}
    onclick={toggleSplitDirection}
  >
    {#if preferences.splitDirection === 'vertical'}<LayoutPanelLeftIcon
        size={15}
      />{:else}<LayoutPanelTopIcon size={15} />{/if}
  </IconButton>
{/snippet}

{#snippet projectSync()}
  {#if selectedProject && !daemonRoute && !stale && !daemonSwitching && !reconnecting && !credentialExpired && !daemonError && !scopedAuthority && (!activeDaemonID || activeConnection?.local === true)}
    {#key `${activeDaemonID ?? 'direct'}:${draftFenceGeneration}:${selectedProject.uid}`}
      <ProjectSyncStatus
        projectID={selectedProject.id}
        projectUID={selectedProject.uid}
        refreshGeneration={syncRefreshGeneration}
      />
      <IssueSyncStatus
        projectID={selectedProject.id}
        projectName={selectedProject.name}
        refreshGeneration={syncRefreshGeneration}
      />
    {/key}
  {/if}
{/snippet}

{#snippet linkWarningBanner()}
  {#if linkWarning && linkWarning.projectUID === route.projectUID}
    <p class="link-warning" role="status">{linkWarning.message}</p>
  {/if}
{/snippet}

{#snippet listPane()}
  <div class="list-column kata-list">
    {@render linkWarningBanner()}
    {#if route.issueUID && route.graph}
      {#if projection.selected_graph && projection.selected_detail}
        {#snippet graphActions()}
          {@render projectSync()}
          {@render paneDirection()}
        {/snippet}
        <IssueGraph
          headerActions={graphActions}
          graph={projection.selected_graph}
          sourceIssue={projection.selected_detail.issue}
          layoutDirection={preferences.splitDirection === 'horizontal' ? 'LR' : 'TB'}
          onBack={closeGraph}
          onSelectIssue={(uid: string) => {
            if (uid !== route.issueUID) openGraph(uid)
          }}
        />
      {:else}
        <section class="detail-unavailable" role="status" aria-label="Selected issue status">
          The reachable graph is unavailable from the current authority.
        </section>
      {/if}
    {:else}
      {#snippet filtersToolbar()}
        <IssueFilters
          filters={inputFilters}
          projects={projection.projects}
          {projectView}
          showStatus={currentView.view !== 'logbook'}
          onChange={updateFilters}
          onSubmitSearch={submitSearch}
        />
      {/snippet}
      {#snippet projectRecurrences()}
        {@render projectSync()}
        {#if selectedProject && !scopedAuthority}
          {#key selectedProject.uid}
            <ProjectRecurrences
              projectID={selectedProject.id}
              actor={selfActor ?? 'kata-web'}
              disabled={!projectWideMutationAllowed || mutationPending}
              {draftFenceGeneration}
              refreshKey={`${recurrenceRevision}:${draftResetGeneration}`}
              onCreate={onCreateRecurrence}
              onPatch={onPatchRecurrence}
              onDelete={onDeleteRecurrence}
            />
          {/key}
        {/if}
      {/snippet}
      {#if githubError && viewName === 'inbox' && !firstRun}
        <div class="github-import-error" role="alert">
          <span>{githubError}</span>
          <Button
            size="sm"
            label="Retry GitHub import"
            disabled={mutationPending}
            onclick={() => void importGitHub()}
          />
          <Button
            size="sm"
            label="Dismiss"
            disabled={mutationPending}
            onclick={() => (githubError = '')}
          />
        </div>
      {/if}
      <IssueCollection
        {partial}
        openProjects={projection.projects.filter((project) => project.open_count > 0).length}
        lead={firstRun ? firstTask : undefined}
        {viewer}
        toolbar={filtersToolbar}
        {filtered}
        headerAccessory={projectRecurrences}
        layoutControl={viewName === 'all' ? layoutControl : undefined}
        now={connectionNow}
        resultsKey={JSON.stringify([route.projectUID ?? null, route.filters])}
        {navigationGeneration}
        currentView={collectionView}
        issueCatalog={list.issues}
        scopeLabel={scopeLabel()}
        scopedProjectName={selectedProject?.name ?? null}
        {projectView}
        {detailBeside}
        splitDirection={preferences.splitDirection}
        onSplitDirectionChange={setSplitDirection}
        {selectedIssueUID}
        {loading}
        statusFilter={listStatus}
        readyIssueUIDs={list.member_issue_uid_set}
        onSelect={(issue: KataTaskSummary) => selectIssue(issue.uid)}
        onStatusAction={canMutate && !mutationPending
          ? (issue: KataTaskSummary) => {
              selectIssue(issue.uid)
              statusRequest = { uid: issue.uid, generation: ++statusRequestGeneration }
            }
          : undefined}
        onOpenGraph={(issue: KataTaskSummary) => openGraph(issue.uid)}
        empty={firstRun && workspaceEmpty
          ? blankEmpty
          : !loading && projection.projects.length === 0
            ? noProjects
            : undefined}
      />
      {#if viewName === 'logbook' && onShowMoreLogbook}
        {@const loaded = snapshot.collection.filter((issue) => issue.status === 'closed').length}
        {@const total = snapshot.closed_total ?? loaded}
        <div class="logbook-page">
          <span aria-live="polite">{loaded} of {total} closed tasks</span>
          {#if loaded < total}
            <Button
              size="sm"
              label={loaded >= maxDoneLimit ? 'Load all' : 'Show more'}
              disabled={loading}
              onclick={onShowMoreLogbook}
            />
          {/if}
        </div>
      {/if}
    {/if}
  </div>
{/snippet}

{#snippet layoutControl()}
  <SegmentedControl
    class="layout-toggle"
    ariaLabel="Layout"
    value={boardRoute ? 'board' : 'list'}
    options={[
      { value: 'list', label: 'List', title: 'List and detail' },
      { value: 'board', label: 'Board', title: 'Columns of cards' },
    ]}
    onchange={setLayout}
  >
    {#snippet segment(option: { value: string; label: string })}
      <span class="layout-segment">
        {#if option.value === 'board'}
          <KanbanIcon size={14} strokeWidth={1.8} aria-hidden="true" />
        {:else}
          <ListIcon size={14} strokeWidth={1.8} aria-hidden="true" />
        {/if}
        <span class="layout-segment-label">{option.label}</span>
      </span>
    {/snippet}
  </SegmentedControl>
{/snippet}

{#snippet boardPane()}
  <div class="list-column board-pane">
    {@render linkWarningBanner()}
    <!-- The same header as the list, so switching layouts keeps every control in place. -->
    <div class="board-header">
      <PageHeader level={2} title={scopeLabel()}>
        {#snippet trailing()}
          {@render projectSync()}
        {/snippet}
        {#snippet actions()}
          {@render layoutControl()}
          {#if boardParents.size}
            <TaskTreeToggle expanded={boardExpanded} onclick={toggleAllBoardParents} />
          {/if}
          <DisplayMenu>
            <div class="display-menu__section">
              <div class="display-menu__title">Cards</div>
              <SegmentedControl
                ariaLabel="Cards"
                options={[
                  { value: 'comfortable', label: 'Comfortable' },
                  { value: 'compact', label: 'Compact' },
                ]}
                value={preferences.boardCompact ? 'compact' : 'comfortable'}
                onchange={(value) =>
                  onPreferencesChange({ ...preferences, boardCompact: value === 'compact' })}
                block
              />
            </div>
            <div class="display-menu__section">
              <Checkbox
                checked={preferences.boardHighlightRemote}
                label="Highlight changes by others"
                onchange={(checked) =>
                  onPreferencesChange({ ...preferences, boardHighlightRemote: checked })}
              />
            </div>
          </DisplayMenu>
        {/snippet}
      </PageHeader>
    </div>
    <IssueFilters
      filters={inputFilters}
      projects={projection.projects}
      {projectView}
      onChange={updateFilters}
      onSubmitSearch={submitSearch}
    />
    <!-- A board belongs to one project: switching projects drops half-typed
         forms, so a card typed for one project is never created in another. -->
    {#key selectedProject?.uid ?? 'all'}
      <IssueBoard
        bind:this={boardView}
        issues={boardIssues}
        {selectedIssueUID}
        showProject={!selectedProject}
        {loading}
        moveBlockedReason={writeBlockedReason ??
          (scopedAuthority ? 'This credential can only change one task.' : undefined)}
        onOpenIssue={(issue: KataTaskSummary) => selectIssue(issue.uid)}
        taskHref={matchHref}
        onOpenMatch={selectIssue}
        onMoveIssue={onMoveBoardIssue}
        onCompleteIssue={onCompleteBoardIssue}
        drafts={taskDrafts}
        cardDraftUID={selectedProject?.uid}
        {searchReferences}
        onAskIssue={onAskBoardIssue}
        {viewer}
        doneTotal={snapshot.closed_total}
        onShowMoreDone={onShowMoreBoardDone}
        onOpenLogbook={() => openView('logbook')}
        busy={mutationPending || listBehind}
        {draftFenceGeneration}
        compact={preferences.boardCompact}
        highlightRemoteChanges={preferences.boardHighlightRemote}
        scopeKey={`${selectedProject?.uid ?? 'all'}|${JSON.stringify(route.filters)}`}
        onAddCard={selectedProject &&
        onCreateBoardIssue &&
        !readOnly &&
        snapshot.capabilities.writable &&
        !scopedAuthority
          ? (title: string, forceNew = false) =>
              onCreateBoardIssue(selectedProject.id, title, forceNew)
          : undefined}
        newCardHidden={(title: string) => filtersHideNewCard(route.filters, title)}
        {mutationMessage}
        {today}
        {openDependents}
        evidenceOptional={snapshot.capabilities.auth_kind === 'web_local'}
        onClearFilters={clearCardFilters}
        collapsedColumns={preferences.collapsedBoardColumns}
        onToggleColumn={(id: string) => toggleBoardFold('collapsedBoardColumns', id)}
        {filtered}
        foldedParents={preferences.collapsedBoardParents}
        onToggleParent={(uid: string) => toggleBoardFold('collapsedBoardParents', uid)}
      />
    {/key}
  </div>
{/snippet}

{#snippet docbankConnect(connected: () => void)}
  {#if daemonSettingsAvailable}
    {#key `${activeDaemonID ?? 'direct'}:${draftFenceGeneration}`}
      <DocbankSettings
        part="task"
        postFetch={searchSettingsPostFetch}
        authorized={canAdministerDaemon}
        onSaved={() => {
          connected()
          onDaemonSettingsSaved()
        }}
      />
    {/key}
  {/if}
{/snippet}

{#snippet detailPane()}
  <div class="detail-column">
    {#if projection.selected_state === 'available' && projection.selected_detail}
      <IssueDetail
        evidenceOptional={snapshot.capabilities.auth_kind === 'web_local'}
        issue={projection.selected_detail}
        {today}
        {selfActor}
        attentionViewer={viewer}
        events={[...projection.selected_history]}
        issueCatalog={list.issues}
        {searchReferences}
        {linkFilters}
        onLinkFiltersChange={(next: KataLinkFilters) => {
          linkFilters = next
        }}
        projects={[...projection.projects]}
        {ownerOptions}
        selectedRecurrences={[...projection.selected_recurrences]}
        actionsDisabled={!canMutate || mutationPending || projection.selected_pending === true}
        authorityBlocked={stale || projection.selected_pending === true}
        pending={projection.selected_pending === true}
        {statusRequest}
        onStatusRequestConsumed={() => {
          statusRequest = null
        }}
        graphOpen={route.graph}
        onCloseGraph={closeGraph}
        attachmentsEnabled={Boolean(snapshot.capabilities.attachments)}
        daemonName={attachmentDaemonName}
        {onUploadAttachment}
        docbankMissing={docbankConnect}
        administrativeActionsAllowed={!scopedAuthority}
        {draftResetGeneration}
        {draftFenceGeneration}
        drafts={taskDrafts}
        movePending={mutationPending}
        {onMoveIssue}
        {onPatchMetadata}
        {onAddComment}
        mutationError={captureOpen ? undefined : mutationMessage}
        onMarkHandled={canMutate ? onMarkHandled : undefined}
        {selectedCommentUID}
        {returnComment}
        {onEditIssue}
        {onAssignOwner}
        {onClaimAssignment}
        {onUnassignOwner}
        {onSetPriority}
        {onAddLabel}
        {onRemoveLabel}
        {onCloseIssue}
        {onReopenIssue}
        onSelectIssue={(target: IssueNavigationTarget) => {
          returnComment = target.returnComment
          selectedCommentUID = target.commentUID
          selectIssue(target.uid)
        }}
        onOpenGraph={(issue: KataTaskDetail['issue']) => openGraph(issue.uid)}
        {onCreateRecurrence}
      />
    {:else}
      <section class="detail-unavailable" role="status" aria-label="Selected issue status">
        {projection.selected_state === 'archived'
          ? 'This issue is archived.'
          : 'This issue is unavailable from the current authority.'}
      </section>
    {/if}
  </div>
{/snippet}

<QuickCapture
  open={captureOpen}
  bind:draft={captureDraft}
  bind:projectUID={captureProjectUID}
  disabled={newTaskBlockedReason !== undefined}
  {draftFenceGeneration}
  projects={projectWideMutationAllowed && !captureParent
    ? projection.projects.map((project) => ({ uid: project.uid, name: project.name }))
    : undefined}
  {defaultProjectUID}
  onClose={() => {
    captureOpen = false
  }}
  onSubmit={submitCapture}
  taskHref={matchHref}
  onOpenIssue={(uid: string) => {
    captureOpen = false
    selectIssue(uid)
  }}
/>

<style>
  .kata-feature {
    height: 100%;
    min-height: 0;
    background: var(--bg-primary);
    color: var(--text-primary);
    display: flex;
    flex-direction: column;
    position: relative;
  }

  .active-connection {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.25rem 1rem;
    padding: 0.375rem 0.75rem;
    border-start-start-radius: 0;
    border-end-start-radius: 0;
    border-inline-start: 0.25rem solid var(--accent-amber);
    background: color-mix(in srgb, var(--accent-amber) 15%, var(--bg-surface));
    color: var(--text-primary);
    font-size: var(--font-size-xs);
    overflow-wrap: anywhere;
  }

  /* Touch: a 44px Retry target, with as much banner below it as above the text. */
  @media (max-width: 640px), (pointer: coarse) {
    .active-connection :global(.kit-button) {
      min-height: 44px;
      margin-block-end: 0.25rem;
    }
  }

  :global(.no-projects .kit-empty-state__title) {
    color: var(--text-secondary);
    line-height: 1.5;
  }

  :global(.no-projects .kit-empty-state__actions) {
    flex-direction: column;
    align-items: center;
    gap: var(--space-4);
  }
  :global(.first-run .kit-empty-state__actions) {
    width: 100%;
    margin-top: 0;
  }
  :global(.first-run.workspace-empty) {
    padding-top: 35px;
  }
  :global(.first-run.workspace-empty .kit-empty-state__title) {
    width: min(720px, 100%);
    max-width: none;
    text-align: left;
    color: var(--text-primary);
    font-size: 18px;
    line-height: 1.3;
  }
  :global(.first-run:not(.workspace-empty)) {
    padding: 8px 12px;
  }
  :global(.first-run:not(.workspace-empty) .kit-empty-state__title) {
    display: none;
  }

  .first-run-actions {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: 8px;
    width: min(720px, 100%);
    text-align: left;
  }
  .first-run-paths {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(min(240px, 100%), 1fr));
    gap: 12px;
    width: 100%;
  }
  .first-run-path {
    display: flex;
    flex-direction: column;
    gap: 8px;
    min-width: 0;
    font-size: var(--font-size-sm);
  }
  .first-run-paths.setup .first-run-path {
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    padding: 12px 16px;
  }
  .first-run-path h3 {
    margin: 0;
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    font-weight: var(--font-weight-semibold, 600);
  }
  .first-run-path p {
    margin: 0;
    color: var(--text-secondary);
  }
  .first-run-description {
    margin: 0 0 10px;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }
  .first-run-options {
    width: 100%;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    margin-top: 6px;
  }
  .first-run-option {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 12px 16px;
    color: var(--text-secondary);
  }
  .first-run-option-copy {
    flex: 1;
    color: var(--text-primary);
    font-size: var(--font-size-sm);
  }
  .first-run-option-copy span {
    color: var(--text-secondary);
  }
  .first-run-actions :global(.capture) {
    width: 100%;
  }
  :global(.first-run:not(.workspace-empty)) .first-run-actions {
    width: 100%;
  }

  .first-run-option + .github-import {
    border-top: 1px solid var(--border-default);
  }
  .first-run-option > :global(svg) {
    flex: none;
    align-self: flex-start;
    font-size: var(--font-size-sm);
    margin-top: calc((1lh - 16px) / 2);
  }
  .github-import-title {
    font-weight: var(--font-weight-semibold, 600);
  }
  .github-import form {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
    margin-top: 8px;
  }
  .github-import input {
    flex: 1 1 150px;
    min-width: 0;
    color: var(--text-primary);
    background: var(--bg-primary);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-sm);
    padding: 6px 8px;
  }
  @media (max-width: 640px) {
    .github-import form {
      flex-direction: column;
    }
    .github-import input {
      flex: auto;
    }
  }
  .github-import p {
    margin: 8px 0 0;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }
  .github-import-alert {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: 8px;
    margin-top: 8px;
  }
  .github-import-alert p {
    margin: 0;
  }
  .github-import-error {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 8px;
    padding: 12px;
  }

  .daemon-fallback-status {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    white-space: nowrap;
  }

  .quiet-button.header-action {
    display: inline-flex;
    flex: 0 0 auto;
    align-items: center;
    justify-content: center;
    width: 28px;
    height: 28px;
    padding: 0;
    border: 1px solid transparent;
    border-radius: var(--radius-md);
    background: transparent;
    color: var(--text-secondary);
    cursor: pointer;
  }

  .quiet-button.header-action:hover:not([aria-disabled='true']) {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }

  .quiet-button[aria-disabled='true'] {
    color: var(--text-muted);
    cursor: not-allowed;
  }

  .accent-button {
    border: 1px solid var(--accent-blue);
    border-radius: var(--radius-md);
    background: var(--accent-blue);
    color: var(--bg-surface);
    height: 28px;
    padding: 0 var(--space-5);
    font: inherit;
    font-size: var(--font-size-md);
    font-weight: 600;
    line-height: 16px;
  }

  .accent-button:hover:not([aria-disabled='true']) {
    filter: brightness(1.08);
  }

  .outline-button {
    background: transparent;
    color: var(--accent-blue);
  }

  .accent-button[aria-disabled='true'] {
    opacity: var(--opacity-disabled);
    cursor: not-allowed;
  }

  :is(.kata-feature, .drawer-detail) :global(.mutation-message .kit-notice__message) {
    max-height: 30dvh;
    overflow-y: auto;
  }

  .kata-layout {
    min-height: 0;
    flex: 1;
    display: flex;
  }

  .desktop-navigation {
    flex: none;
    min-height: 0;
    display: flex;
  }

  .navigation-pane {
    min-width: 0;
    min-height: 0;
    display: flex;
  }

  .navigation-pane[hidden] {
    display: none;
  }

  .navigation-strip {
    width: 28px;
    display: flex;
    justify-content: center;
    padding-top: var(--space-3);
    border-right: 1px solid var(--border-muted);
    background: var(--bg-primary);
  }

  .header-task {
    display: flex;
    align-items: center;
    gap: var(--space-1);
  }

  /* The slim bar and the drawer's header take the sidebar header's 48px. */
  .mobile-navigation-trigger {
    display: none;
    --header-height: var(--layout-header-h);
  }

  :global(.kit-detail-drawer:has(.kata-sidebar) > .kit-detail-drawer__header) {
    box-sizing: border-box;
    height: var(--layout-header-h);
    padding-block: 0;
  }

  .kata-main {
    flex: 1;
    min-width: 0;
    min-height: 0;
    display: flex;
    position: relative;
    overflow: hidden;
  }

  .list-column {
    min-width: 0;
    min-height: 0;
    display: flex;
    flex: 1 1 auto;
    flex-direction: column;
    overflow: hidden;
    background: var(--bg-surface);
    container-type: inline-size;
    container-name: list-pane;
  }

  .logbook-page {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 12px;
    padding: 8px;
    border-top: 1px solid var(--border-default);
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }

  .board-pane {
    /* The shared filter toolbar wraps by the list container's width. */
    container-name: list-pane list;
    background: var(--bg-primary);
  }

  .board-header {
    display: flex;
    align-items: center;
    flex-shrink: 0;
    min-height: var(--layout-header-h);
    padding: 16px 12px 8px;
    background: var(--bg-surface);
  }

  .board-header > :global(.kit-page-header) {
    flex: 1;
    align-items: center;
  }

  /* Icon-only, the task tree button takes the Display button's size and top.
     Scoped to the board so the list's header stays as it is. */
  @container list (max-width: 420px) {
    .board-header :global(.tree-action) {
      align-self: flex-start;
      width: 34px;
    }
  }

  .layout-segment {
    display: inline-flex;
    align-items: center;
    gap: var(--space-2);
  }

  .link-warning {
    flex: none;
    margin: 0;
    border-bottom: 1px solid var(--border-default);
    background: var(--bg-inset);
    color: var(--text-primary);
    padding: var(--space-4) var(--space-5);
    font-size: var(--font-size-sm);
  }
  .detail-column {
    min-width: 0;
    width: 100%;
    min-height: 0;
    display: flex;
  }

  .drawer-detail {
    display: flex;
    flex-direction: column;
    min-height: 100%;
  }

  .drawer-detail > .detail-column {
    flex: 1;
  }

  .detail-unavailable {
    margin: auto;
    padding: var(--space-6);
    color: var(--text-muted);
    text-align: center;
  }

  @media (max-width: 760px) {
    .desktop-navigation {
      display: none;
    }

    .mobile-navigation-trigger {
      display: block;
    }

    .layout-segment-label {
      display: none;
    }
  }
</style>
