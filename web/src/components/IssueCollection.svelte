<script lang="ts">
  import {
    attentionBadgeLabels,
    attentionReasons,
    needsReviewLabel,
    type AttentionViewer,
  } from '../lib/kata/attention'
  /* eslint-disable svelte/prefer-svelte-reactivity */
  import { onDestroy, tick, untrack, type Snippet } from 'svelte'
  import ChevronDownIcon from '@lucide/svelte/icons/chevron-down'
  import ChevronUpIcon from '@lucide/svelte/icons/chevron-up'
  import ListChevronsDownUpIcon from '@lucide/svelte/icons/list-chevrons-down-up'
  import ListChevronsUpDownIcon from '@lucide/svelte/icons/list-chevrons-up-down'
  import { relativeTime, shortDate, localDateString } from '../lib/kata/dates'
  import { kataTaskStatusMatchesFilter } from '../lib/kata/filters'
  import type { KataTaskSearchFilters, KataTaskSummary } from '../lib/kata/types'
  import type { KataCurrentView } from '../lib/kata/authority'
  import {
    DEFAULT_KATA_TASK_SORT,
    sortKataTasks,
    toggleKataTaskSort,
    type KataTaskSort,
    type KataTaskSortKey,
  } from '../lib/kata/sort'
  import {
    Avatar,
    Chip,
    CopyValue,
    EmptyState,
    PageHeader,
    SplitResizeHandle,
    Setting,
    copyToClipboard,
    jsonCodec,
    overlayScrollbars,
    showFlash,
    type SplitResizeEvent,
  } from '@kenn-io/kit-ui'
  import ColumnPicker from './ColumnPicker.svelte'
  import {
    KATA_OPTIONAL_TASK_COLUMNS,
    clampColumnWidth,
    loadKataTaskColumnVisibility,
    loadKataTaskColumnWidths,
    persistKataTaskColumnVisibility,
    persistKataTaskColumnWidths,
    summarizeBlockedBy,
    type KataOptionalTaskColumn,
    type KataTaskColumnVisibility,
    type KataTaskColumnWidths,
  } from '../lib/kata/columns'
  import { closedReasonLabel, deadlineDate, scheduledDate } from '../lib/kata/view'
  import { byClosedDesc } from '../lib/kata/board'
  import { markColor } from '../lib/marks'

  export interface KataIssueRevealRequest {
    uid: string
    chain: readonly KataTaskSummary[]
    generation: number
    restoreFocus?: boolean
  }

  interface Props {
    lead?: Snippet | undefined
    toolbar?: Snippet | undefined
    headerAccessory?: Snippet | undefined
    /** A control that switches this list to another layout, such as the board. */
    layoutControl?: Snippet | undefined
    currentView: KataCurrentView
    now: number
    resultsKey?: string
    issueCatalog: readonly KataTaskSummary[]
    scopeLabel?: string
    scopedProjectName?: string | null
    projectView?: boolean
    detailBeside?: boolean
    splitDirection?: 'horizontal' | 'vertical'
    onSplitDirectionChange?: (direction: 'horizontal' | 'vertical') => void
    selectedIssueUID?: string | null
    loading?: boolean
    statusFilter?: KataTaskSearchFilters['status']
    readyIssueUIDs?: ReadonlySet<string>
    resetGeneration?: number
    navigationGeneration?: number
    revealRequest?: KataIssueRevealRequest | null
    onSelect: (issue: KataTaskSummary) => void
    onStatusAction?: ((issue: KataTaskSummary) => void) | undefined
    onOpenGraph?: ((issue: KataTaskSummary) => void) | undefined
    /** Replaces the list, its controls, and the toolbar under the title. */
    empty?: Snippet | undefined
    /** Whose attention the badges read; see AttentionViewer. */
    viewer?: AttentionViewer | undefined
    /** A search or filter is narrowing the list. */
    filtered?: boolean
  }

  const EMPTY_READY_ISSUE_UIDS: ReadonlySet<string> = new Set()

  let {
    lead = undefined,
    toolbar = undefined,
    headerAccessory = undefined,
    layoutControl = undefined,
    currentView,
    now,
    resultsKey = '',
    issueCatalog,
    scopeLabel = undefined,
    scopedProjectName = null,
    projectView = false,
    detailBeside = false,
    splitDirection = 'horizontal',
    onSplitDirectionChange = () => {},
    selectedIssueUID = null,
    loading = false,
    statusFilter = 'all',
    readyIssueUIDs = EMPTY_READY_ISSUE_UIDS,
    resetGeneration = 0,
    navigationGeneration = 0,
    revealRequest = null,
    onSelect,
    onStatusAction = undefined,
    onOpenGraph = undefined,
    empty = undefined,
    viewer = undefined,
    filtered = false,
  }: Props = $props()

  const SORT_STORAGE_KEY = 'kata:issue-sort/v1'
  const restoredColumnVisibility = loadKataTaskColumnVisibility()
  const restoredColumnWidths = loadKataTaskColumnWidths()
  const sortPreference = sortSetting()
  const restoredSort = sortPreference.value
  const initialSort =
    restoredSort.key === 'id' ||
    (restoredSort.key === 'due' &&
      untrack(() => currentView.name === 'today' || currentView.name === 'scheduled'))
      ? restoredSort
      : sortForColumnVisibility(restoredSort, restoredColumnVisibility)
  let sort: KataTaskSort = $state(initialSort)
  let columnVisibility = $state(restoredColumnVisibility)
  let columnWidths = $state<KataTaskColumnWidths>(restoredColumnWidths)
  if (initialSort !== restoredSort) persistSort(initialSort)

  type TaskGridLayout = 'wide' | 'medium' | 'compact' | 'narrow' | 'phone'

  const TASK_COLUMN_TRACKS: Record<
    TaskGridLayout,
    Record<KataOptionalTaskColumn, string | null>
  > = {
    wide: {
      id: 'minmax(56px, 72px)',
      project: 'minmax(112px, 160px)',
      updated: 'minmax(64px, 80px)',
      priority: 'minmax(68px, 80px)',
      due: 'minmax(56px, 70px)',
      owner: 'minmax(72px, 110px)',
      blockedBy: 'minmax(96px, 150px)',
      tags: 'minmax(96px, 200px)',
    },
    medium: {
      id: 'minmax(56px, 72px)',
      project: 'minmax(112px, 160px)',
      updated: 'minmax(64px, 80px)',
      priority: 'minmax(68px, 80px)',
      due: 'minmax(56px, 70px)',
      owner: 'minmax(72px, 110px)',
      blockedBy: 'minmax(96px, 150px)',
      tags: null,
    },
    compact: {
      id: 'minmax(56px, 72px)',
      project: 'minmax(100px, 140px)',
      updated: 'minmax(60px, 76px)',
      priority: 'minmax(64px, 78px)',
      due: 'minmax(54px, 68px)',
      owner: null,
      blockedBy: null,
      tags: null,
    },
    narrow: {
      id: 'minmax(56px, 72px)',
      project: 'minmax(96px, 130px)',
      updated: null,
      priority: 'minmax(62px, 74px)',
      due: 'minmax(54px, 68px)',
      owner: null,
      blockedBy: null,
      tags: null,
    },
    // Fixed widths: a minmax() column grows before the title's 1fr does.
    phone: {
      id: null,
      project: '16px',
      updated: null,
      priority: '62px',
      due: '72px',
      owner: null,
      blockedBy: null,
      tags: null,
    },
  }

  const TASK_TITLE_TRACKS: Record<TaskGridLayout, string> = {
    wide: 'minmax(160px, 1fr)',
    medium: 'minmax(160px, 1fr)',
    compact: 'minmax(150px, 1fr)',
    narrow: 'minmax(140px, 1fr)',
    phone: 'minmax(80px, 1fr)',
  }

  const SORT_HINTS = {
    id: { label: 'ID', asc: 'ascending', desc: 'descending' },
    owner: { label: 'Owner', asc: 'A to Z', desc: 'Z to A' },
    updated: { label: 'Updated', asc: 'oldest first', desc: 'newest first' },
  }
  const DEFAULT_COLUMN_WIDTHS: Record<KataOptionalTaskColumn | 'date' | 'closed', number> = {
    date: 128,
    closed: 150,
    id: 64,
    project: 136,
    due: 64,
    updated: 72,
    priority: 74,
    owner: 96,
    blockedBy: 120,
    tags: 140,
  }

  const dateView = $derived(currentView.name === 'today' || currentView.name === 'scheduled')
  const logbookView = $derived(currentView.name === 'logbook')
  const nowDate = $derived(new Date(now))
  const todayDate = $derived(localDateString(nowDate))
  const displayColumns = $derived(
    KATA_OPTIONAL_TASK_COLUMNS.filter((column) => {
      if (column.id === 'project' && projectView) return false
      if (dateView && (column.id === 'due' || column.id === 'updated')) return false
      if (logbookView && ['due', 'updated', 'priority'].includes(column.id)) return false
      return true
    }),
  )
  const visibleOptionalColumns = $derived(
    displayColumns.filter((column) => columnVisibility[column.id]),
  )
  const visibleColumn = $derived.by(() => {
    const visible: Record<KataOptionalTaskColumn, boolean> = {
      id: false,
      project: false,
      due: false,
      updated: false,
      priority: false,
      owner: false,
      blockedBy: false,
      tags: false,
    }
    for (const column of visibleOptionalColumns) visible[column.id] = true
    return visible
  })
  type RenderedColumn =
    | { kind: 'task'; id: KataOptionalTaskColumn }
    | { kind: 'date' }
    | { kind: 'closed' }
  const renderedColumns = $derived.by<RenderedColumn[]>(() => {
    const taskColumns = visibleOptionalColumns.map((column) => ({
      kind: 'task' as const,
      id: column.id,
    }))
    return [
      ...taskColumns.filter((column) => column.id === 'id'),
      ...taskColumns.filter((column) => column.id === 'project'),
      ...(dateView ? [{ kind: 'date' as const }] : []),
      ...(logbookView ? [{ kind: 'closed' as const }] : []),
      ...taskColumns.filter((column) => column.id !== 'id' && column.id !== 'project'),
    ]
  })
  // null is Logbook's order, last closed first, which no saved sort changes.
  const effectiveSort = $derived.by((): KataTaskSort | null => {
    if (logbookView) return null
    const keyColumn = optionalColumnForSort(sort.key)
    return keyColumn &&
      keyColumn !== 'id' &&
      !renderedColumns.some(
        (column) =>
          (column.kind === 'task' && column.id === keyColumn) ||
          (column.kind === 'date' && keyColumn === 'due'),
      )
      ? { key: 'title', direction: 'asc' }
      : sort
  })

  function trackForColumn(layout: TaskGridLayout, column: KataOptionalTaskColumn): string | null {
    // A phone keeps its fixed tracks, whatever widths were saved or sort is on.
    if (layout === 'phone') return TASK_COLUMN_TRACKS.phone[column]
    if (column === 'project' && detailBeside) return '16px'
    const base =
      TASK_COLUMN_TRACKS[layout][column] ??
      (column === 'owner' && effectiveSort?.key === 'owner'
        ? TASK_COLUMN_TRACKS.medium.owner
        : null)
    if (!base) return null
    const width = columnWidths[column]
    return width === undefined ? base : `minmax(48px, ${width}px)`
  }

  function taskGridColumns(layout: TaskGridLayout): string {
    return [
      TASK_TITLE_TRACKS[layout],
      ...renderedColumns.map((column) => {
        if (column.kind === 'date') {
          if (layout === 'phone') return '96px'
          return columnWidths.date === undefined
            ? 'minmax(96px, 128px)'
            : `minmax(48px, ${columnWidths.date}px)`
        }
        if (column.kind === 'closed') {
          if (layout === 'phone') return '110px'
          return columnWidths.closed === undefined
            ? 'minmax(110px, 150px)'
            : `minmax(48px, ${columnWidths.closed}px)`
        }
        return trackForColumn(layout, column.id) ?? ''
      }),
    ].join(' ')
  }

  let wideGridColumns = $derived(taskGridColumns('wide'))
  let mediumGridColumns = $derived(taskGridColumns('medium'))
  let compactGridColumns = $derived(taskGridColumns('compact'))
  let narrowGridColumns = $derived(taskGridColumns('narrow'))
  let phoneGridColumns = $derived(taskGridColumns('phone'))

  let expanded: Record<string, boolean> = $state({})
  let hoveredRowUID = $state<string | null>(null)
  let focusedRowUID = $state<string | null>(null)
  let tableFrame: HTMLDivElement | null = $state(null)
  let tableHeader: HTMLDivElement | null = $state(null)
  let tableBody = $state<HTMLDivElement | null>(null)
  let lastResetGeneration = $state<number | null>(null)
  let temporaryRevealChain = $state<readonly KataTaskSummary[]>([])
  let revealOwnedExpansionUIDs = $state<ReadonlySet<string>>(new Set())
  let lastRevealGeneration: number | null = null
  let anchorMeasurementGeneration = 0
  let catalogByUID = $derived(new Map(issueCatalog.map((issue) => [issue.uid, issue])))
  let catalogByHierarchyKey = $derived(
    new Map(issueCatalog.map((issue) => [issueHierarchyKey(issue), issue])),
  )

  function parentUIDOf(issue: KataTaskSummary): string | undefined {
    return (
      issue.parent?.uid ??
      (issue.parent_short_id
        ? catalogByHierarchyKey.get(`${issue.project_uid}:${issue.parent_short_id}`)?.uid
        : undefined)
    )
  }

  const keepsSystemViewGroups = $derived(
    // Needs attention keeps its urgency groups: they are the point of the view.
    ['today', 'scheduled', 'delegated', 'logbook', 'attention'].includes(currentView.name),
  )
  // Project lists are flat; system views retain their date and handoff groups.
  let isProjectScoped = $derived(Boolean(scopedProjectName) && !keepsSystemViewGroups)
  let statusVisibleGroups = $derived(filterGroupsByStatus(currentView.groups, statusFilter))
  let flatIssues = $derived(
    isProjectScoped ? topLevelIssues(statusVisibleGroups.flatMap((group) => group.issues)) : [],
  )

  // For the Today view, the kata daemon hands us a "This evening"
  // sub-bucket alongside "Today". That bucket is a daemon-side
  // concept that confuses users coming from Things-style apps, so we
  // merge it into the Today group on the way to the renderer. The
  // raw group data is untouched — purely a visual collapse, and the
  // merge only runs on the Today view so a future daemon-provided
  // "evening" bucket in any other view passes through unchanged.
  let candidateGroups = $derived.by(() => {
    if (isProjectScoped) return []
    const groups = statusVisibleGroups.map((group) => ({ ...group, issues: [...group.issues] }))
    if (currentView.name === 'today') {
      const todayIdx = groups.findIndex((group) => group.id === 'today')
      const eveningIdx = groups.findIndex((group) => group.id === 'evening')
      if (eveningIdx >= 0) {
        if (todayIdx >= 0) {
          groups[todayIdx]!.issues.push(...groups[eveningIdx]!.issues)
          groups.splice(eveningIdx, 1)
        } else {
          groups[eveningIdx] = { ...groups[eveningIdx]!, id: 'today', title: 'Today' }
        }
      }
    }
    return groups
  })
  let issueGroupByUID = $derived.by(() => {
    const groupByUID = new Map<string, string>()
    for (const group of candidateGroups) {
      for (const issue of group.issues) groupByUID.set(issue.uid, group.id)
    }
    return groupByUID
  })

  let shouldFlatten = $derived(
    !isProjectScoped &&
      !keepsSystemViewGroups &&
      (effectiveSort?.key === 'updated' || effectiveSort?.key === 'due') &&
      candidateGroups.length > 1,
  )

  let childrenByParentUID = $derived.by(() => {
    const children = new Map<string, KataTaskSummary[]>()
    for (const issue of issueCatalog) {
      const parentUID = parentUIDOf(issue)
      if (!parentUID) continue
      const parentGroup = issueGroupByUID.get(parentUID)
      const childGroup = issueGroupByUID.get(issue.uid)
      if (
        !shouldFlatten &&
        parentGroup !== undefined &&
        childGroup !== undefined &&
        // Last closed first gives a same-day subtask its own row.
        (parentGroup !== childGroup || effectiveSort === null)
      )
        continue
      const siblings = children.get(parentUID)
      if (siblings) siblings.push(issue)
      else children.set(parentUID, [issue])
    }
    return children
  })

  let visibleGroups = $derived.by(() => {
    if (effectiveSort === null) return candidateGroups
    return candidateGroups
      .map((group) => {
        const visibleKeys = new Set(group.issues.map(issueHierarchyKey))
        return { ...group, issues: topLevelIssues(group.issues, visibleKeys) }
      })
      .filter((group) => group.issues.length > 0)
  })

  let globalSortedIssues = $derived(
    shouldFlatten
      ? sortIssues(topLevelIssues(candidateGroups.flatMap((group) => group.issues)))
      : [],
  )
  let sortedGroups = $derived(
    visibleGroups.map((group) => ({
      ...group,
      issues: sortIssues(group.issues),
    })),
  )
  let ordinaryRootIssues = $derived.by(() => {
    if (isProjectScoped) return sortIssues(flatIssues)
    if (shouldFlatten) return globalSortedIssues
    return sortedGroups.flatMap((group) => group.issues)
  })
  let visibleTemporaryRevealChain = $derived(revealChainForStatus(temporaryRevealChain))
  let hasTemporaryReveal = $derived(visibleTemporaryRevealChain.length > 0)
  let visibleRootIssues = $derived.by(() => {
    const chainUIDs = new Set(visibleTemporaryRevealChain.map((issue) => issue.uid))
    const ordinary = ordinaryRootIssues.filter(
      (issue) => !chainUIDs.has(issue.uid) || issue.uid === visibleTemporaryRevealChain[0]?.uid,
    )
    const root = visibleTemporaryRevealChain[0]
    return root && !ordinary.some((issue) => issue.uid === root.uid)
      ? [root, ...ordinary]
      : ordinary
  })
  let knownExpandableIssues = $derived.by(() => collectKnownExpandableIssues(visibleRootIssues))
  let hasExpandableVisibleRows = $derived(knownExpandableIssues.length > 0)
  let allKnownExpandableRowsExpanded = $derived(
    hasExpandableVisibleRows &&
      knownExpandableIssues.every((issue) => expanded[issue.uid] === true),
  )
  let hasAnyExpandedRows = $derived(Object.values(expanded).some(Boolean))

  // Keep the first paint small. Scrolling and keyboard navigation reveal more
  // rows through the same batch limit, while counts still cover the full list.
  const ROW_LIMIT_STEP = 75
  let listKey = $derived(JSON.stringify([currentView.name, resultsKey]))
  // showRows overrides this; a new list key recomputes it in the same render.
  let rowLimit = $derived.by(() => {
    void listKey
    return ROW_LIMIT_STEP
  })

  let rootIndexByUID = $derived(
    new Map(visibleRootIssues.map((issue, index) => [issue.uid, index])),
  )

  function rootIndexOf(uid: string | null | undefined): number {
    const seen = new Set<string>()
    while (uid && !seen.has(uid)) {
      const index = rootIndexByUID.get(uid)
      if (index !== undefined) return index
      seen.add(uid)
      const issue = catalogByUID.get(uid)
      uid = issue ? parentUIDOf(issue) : undefined
    }
    return -1
  }

  let pinnedRows = $derived.by(() => {
    // Refresh focus pins even when there is no selection to look up.
    void rootIndexByUID
    const key = listKey
    const focusedUID = untrack(() => {
      const active = typeof document === 'undefined' ? null : document.activeElement
      const row = active?.closest('.row-frame')?.querySelector<HTMLButtonElement>('button.row')
      return row?.dataset.listKey === key && tableBody?.contains(row) ? row.dataset.uid : undefined
    })
    return Math.max(rootIndexOf(selectedIssueUID), rootIndexOf(focusedUID)) + 1
  })
  let renderedLimit = $derived(Math.max(rowLimit, pinnedRows))
  let rowSentinel: HTMLDivElement | null = $state(null)
  let hasHiddenRows = $derived(visibleRootIssues.length > renderedLimit)
  let renderedRoots = $derived(visibleRootIssues.slice(0, renderedLimit))
  let renderedGroups = $derived.by(() => {
    let remaining = renderedLimit
    const groups = []
    for (const group of sortedGroups) {
      if (remaining <= 0) break
      groups.push({
        ...group,
        total: group.issues.length,
        issues: group.issues.slice(0, remaining),
      })
      remaining -= group.issues.length
    }
    return groups
  })

  function showRows(count: number): void {
    if (count > rowLimit) rowLimit = count
  }

  // Rows revealed by a pin stay rendered after selection or focus moves away.
  $effect(() => {
    showRows(pinnedRows)
  })

  function sortSetting(): Setting<KataTaskSort> {
    const validKeys: KataTaskSortKey[] = ['priority', 'title', 'updated', 'owner', 'id', 'due']
    return new Setting(
      SORT_STORAGE_KEY,
      DEFAULT_KATA_TASK_SORT,
      jsonCodec((value): value is KataTaskSort => {
        if (!value || typeof value !== 'object') return false
        const candidate = value as Partial<KataTaskSort>
        return (
          !!candidate.key &&
          validKeys.includes(candidate.key) &&
          (candidate.direction === 'asc' || candidate.direction === 'desc')
        )
      }),
    )
  }

  function persistSort(next: KataTaskSort) {
    sortPreference.set(next)
  }

  function handleSortClick(key: KataTaskSortKey) {
    sort = toggleKataTaskSort(sort, key)
    persistSort(sort)
  }

  function optionalColumnForSort(key: KataTaskSortKey): KataOptionalTaskColumn | null {
    if (key === 'updated' || key === 'priority' || key === 'owner' || key === 'id' || key === 'due')
      return key
    return null
  }

  function sortForColumnVisibility(
    current: KataTaskSort,
    visibility: KataTaskColumnVisibility,
  ): KataTaskSort {
    const activeSortColumn = optionalColumnForSort(current.key)
    return activeSortColumn && !visibility[activeSortColumn]
      ? { key: 'title', direction: 'asc' }
      : current
  }

  function setColumnVisibility(next: KataTaskColumnVisibility): void {
    const activeSortColumn = optionalColumnForSort(sort.key)
    const nextSort =
      activeSortColumn && columnVisibility[activeSortColumn]
        ? sortForColumnVisibility(sort, next)
        : sort
    if (nextSort !== sort) {
      sort = nextSort
      persistSort(sort)
    }
    columnVisibility = next
    persistKataTaskColumnVisibility(next)
  }

  let resizeStartWidths: Partial<Record<KataOptionalTaskColumn | 'date' | 'closed', number>> = {}
  let measuredColumnWidths = $state<KataTaskColumnWidths>({})

  function rememberColumnWidth(
    column: KataOptionalTaskColumn | 'date' | 'closed',
    event: FocusEvent,
  ): void {
    const heading = (event.currentTarget as HTMLElement | null)?.parentElement
    const measured = heading?.getBoundingClientRect().width
    if (measured && measured > 0) {
      measuredColumnWidths = { ...measuredColumnWidths, [column]: Math.round(measured) }
    }
  }

  function resizeStartWidth(
    column: KataOptionalTaskColumn | 'date' | 'closed',
    event: KeyboardEvent | PointerEvent,
  ): number {
    const heading = (event.currentTarget as HTMLElement | null)?.parentElement?.parentElement
    const measured = heading?.getBoundingClientRect().width
    return measured && measured > 0
      ? Math.round(measured)
      : (columnWidths[column] ?? DEFAULT_COLUMN_WIDTHS[column])
  }

  function beginColumnResize(
    column: KataOptionalTaskColumn | 'date' | 'closed',
    event: KeyboardEvent | PointerEvent,
  ): void {
    resizeStartWidths = { ...resizeStartWidths, [column]: resizeStartWidth(column, event) }
  }

  function updateColumnWidth(
    column: KataOptionalTaskColumn | 'date' | 'closed',
    event: SplitResizeEvent,
  ): void {
    const start = resizeStartWidths[column] ?? DEFAULT_COLUMN_WIDTHS[column]
    const width = clampColumnWidth(start + event.delta)
    columnWidths = { ...columnWidths, [column]: width }
    measuredColumnWidths = { ...measuredColumnWidths, [column]: width }
  }

  function persistColumnWidth(
    column: KataOptionalTaskColumn | 'date' | 'closed',
    event: SplitResizeEvent,
  ): void {
    updateColumnWidth(column, event)
    persistKataTaskColumnWidths(columnWidths)
  }

  function copyTaskID(issue: KataTaskSummary): void {
    void copyToClipboard(issue.short_id).then((copied) => {
      if (copied) showFlash(`Copied ${issue.short_id}`, { tone: 'success' })
    })
  }

  function dateCell(issue: KataTaskSummary): { label: string; overdue: boolean } {
    const deadline = deadlineDate(issue)
    if (deadline) {
      return {
        label: `Due ${shortDate(deadline, nowDate)}`,
        overdue: deadline < todayDate,
      }
    }
    const scheduled = scheduledDate(issue)
    if (!scheduled) return { label: '', overdue: false }
    const date = scheduled === todayDate ? 'today' : shortDate(scheduled, nowDate)
    return { label: `Scheduled ${date}`, overdue: false }
  }

  function rowUIDFromTarget(target: EventTarget | null): string | null {
    return target instanceof Element
      ? (target.closest<HTMLElement>('.row-frame')?.dataset.rowUid ?? null)
      : null
  }

  function handleRowsPointerOver(event: PointerEvent): void {
    const uid = rowUIDFromTarget(event.target)
    if (uid !== hoveredRowUID) hoveredRowUID = uid
  }

  function handleRowsPointerLeave(): void {
    hoveredRowUID = null
  }

  function handleRowsFocusIn(event: FocusEvent): void {
    const uid = rowUIDFromTarget(event.target)
    if (uid !== focusedRowUID) focusedRowUID = uid
  }

  function handleRowsFocusOut(event: FocusEvent): void {
    const next = event.relatedTarget
    if (next instanceof Node && (event.currentTarget as HTMLElement).contains(next)) {
      const uid = rowUIDFromTarget(next)
      if (uid !== focusedRowUID) focusedRowUID = uid
      return
    }
    focusedRowUID = null
  }

  function sortIssues(issues: readonly KataTaskSummary[]): KataTaskSummary[] {
    // Open tasks, listed when the status filter includes them, go after closed ones.
    if (effectiveSort === null)
      return [...issues].sort(
        (a, b) => Number(!a.closed_at) - Number(!b.closed_at) || byClosedDesc(a, b),
      )
    return sortKataTasks(
      issues,
      effectiveSort,
      unsortedVisibleChildren,
      dateView ? (issue) => deadlineDate(issue) ?? scheduledDate(issue) : deadlineDate,
    )
  }

  function viewTitle(view: KataCurrentView): string {
    if (scopeLabel) return scopeLabel
    return view.name.charAt(0).toUpperCase() + view.name.slice(1)
  }

  function totalFilteredIssues(): number {
    return statusVisibleGroups.reduce((sum, group) => sum + group.issues.length, 0)
  }

  function isSelected(issue: KataTaskSummary): boolean {
    return selectedIssueUID === issue.uid
  }

  function rowElement(body: HTMLDivElement, uid: string): HTMLElement | null {
    return (
      Array.from(body.querySelectorAll<HTMLElement>('button.row[data-uid]')).find(
        (row) => row.dataset.uid === uid,
      ) ?? null
    )
  }

  function revealSuccessor(issue: KataTaskSummary): KataTaskSummary | undefined {
    const index = visibleTemporaryRevealChain.findIndex((candidate) => candidate.uid === issue.uid)
    return index >= 0 ? visibleTemporaryRevealChain[index + 1] : undefined
  }

  function hasChildren(issue: KataTaskSummary): boolean {
    return revealSuccessor(issue) !== undefined || unsortedVisibleChildren(issue).length > 0
  }

  function priorityLabel(priority: number | undefined): string | null {
    if (priority === undefined) return null
    return `P${priority}`
  }

  function issueHierarchyKey(issue: KataTaskSummary): string {
    return `${issue.project_uid}:${issue.short_id}`
  }

  function parentHierarchyKey(issue: KataTaskSummary): string | null {
    const parent = issue.parent?.uid ? catalogByUID.get(issue.parent.uid) : undefined
    if (parent) return issueHierarchyKey(parent)
    if (issue.parent_short_id) return `${issue.project_uid}:${issue.parent_short_id}`
    return null
  }

  function issueMatchesStatusFilter(issue: KataTaskSummary): boolean {
    return kataTaskStatusMatchesFilter(issue, statusFilter, readyIssueUIDs)
  }

  function revealChainForStatus(chain: readonly KataTaskSummary[]): readonly KataTaskSummary[] {
    if (statusFilter !== 'ready') return chain
    const target = chain[chain.length - 1]
    if (!target || !issueMatchesStatusFilter(target)) return []
    return chain.every(issueMatchesStatusFilter) ? chain : [target]
  }

  function filterGroupsByStatus(
    groups: KataCurrentView['groups'],
    status: KataTaskSearchFilters['status'],
  ): KataCurrentView['groups'] {
    return groups
      .map((group) => ({
        ...group,
        issues: group.issues.filter((issue) =>
          kataTaskStatusMatchesFilter(issue, status, readyIssueUIDs),
        ),
      }))
      .filter((group) => group.issues.length > 0)
  }

  function topLevelIssues(
    issues: readonly KataTaskSummary[],
    visibleKeys: ReadonlySet<string> = new Set(issues.map(issueHierarchyKey)),
  ): KataTaskSummary[] {
    // A child collapses into its parent only when that parent is actually
    // present in the visible set. Search and filter results often surface a
    // matching child without its parent; those rows must still render as
    // their own top-level row instead of vanishing into a missing ancestor.
    return issues.filter((issue) => {
      const parentKey = parentHierarchyKey(issue)
      return parentKey === null || !visibleKeys.has(parentKey)
    })
  }

  function collectKnownExpandableIssues(issues: readonly KataTaskSummary[]): KataTaskSummary[] {
    const expandable: KataTaskSummary[] = []
    const seen = new Set<string>()

    const visit = (issue: KataTaskSummary) => {
      if (seen.has(issue.uid)) return
      seen.add(issue.uid)
      if (hasChildren(issue)) expandable.push(issue)
      if (expanded[issue.uid] !== true) return
      for (const child of unsortedVisibleChildren(issue)) visit(child)
    }

    for (const issue of issues) visit(issue)
    return expandable
  }

  function expandIssueTree(
    issue: KataTaskSummary,
    nextExpanded: Record<string, boolean>,
    seen: Set<string>,
  ): void {
    if (!hasChildren(issue) || seen.has(issue.uid)) return
    seen.add(issue.uid)
    revealOwnedExpansionUIDs = new Set(
      [...revealOwnedExpansionUIDs].filter((uid) => uid !== issue.uid),
    )
    nextExpanded[issue.uid] = true
    expanded = { ...expanded, ...nextExpanded }

    for (const child of unsortedVisibleChildren(issue)) expandIssueTree(child, nextExpanded, seen)
  }

  function expandAllVisible(): void {
    if (allKnownExpandableRowsExpanded) return
    const nextExpanded = { ...expanded }
    const seen = new Set<string>()
    for (const issue of visibleRootIssues) expandIssueTree(issue, nextExpanded, seen)
  }

  function collapseAllVisible() {
    if (!hasAnyExpandedRows) return
    expanded = {}
    revealOwnedExpansionUIDs = new Set()
    cancelPendingKeyboardSelect()
  }

  function toggleExpand(issue: KataTaskSummary, event: MouseEvent | KeyboardEvent): void {
    event.stopPropagation()
    const uid = issue.uid
    const currentlyExpanded = expanded[uid] === true
    revealOwnedExpansionUIDs = new Set(
      [...revealOwnedExpansionUIDs].filter((ownedUID) => ownedUID !== uid),
    )
    expanded = { ...expanded, [uid]: !currentlyExpanded }
  }

  function sortIndicator(key: KataTaskSortKey): 'asc' | 'desc' | null {
    return effectiveSort?.key === key ? effectiveSort.direction : null
  }

  function sortLabel(key: KataTaskSortKey, label: string): string {
    const ind = sortIndicator(key)
    if (ind === 'asc') return `Sort by ${label}, currently ascending`
    if (ind === 'desc') return `Sort by ${label}, currently descending`
    return `Sort by ${label}`
  }

  // Keyboard navigation selects on every step, and each selection kicks
  // off a detail + events fetch upstream. Selection therefore only
  // commits once the keyboard settles: 50ms after the last navigation
  // keydown, and never while a navigation key is still physically held.
  // The held-key gate matters because OS key-repeat intervals are often
  // longer than any reasonable debounce — a timer alone would still
  // commit one fetch per repeated row. Focus itself moves instantly;
  // only the upstream notification waits for the cursor to settle.
  const KEYBOARD_SELECT_DEBOUNCE_MS = 50
  let keyboardSelectTimer: ReturnType<typeof setTimeout> | undefined
  let pendingKeyboardSelectUID: string | null = null
  // Tracked by event.code (physical key), not event.key: "G" is Shift+g,
  // so releasing Shift before g would make keydown record "G" but keyup
  // report "g", stranding the entry and blocking selection until blur.
  const heldNavKeys = new Set<string>()

  function cancelPendingKeyboardSelect() {
    pendingKeyboardSelectUID = null
    if (keyboardSelectTimer !== undefined) {
      clearTimeout(keyboardSelectTimer)
      keyboardSelectTimer = undefined
    }
  }

  onDestroy(cancelPendingKeyboardSelect)

  function clearTemporaryReveal() {
    if (revealOwnedExpansionUIDs.size > 0) {
      expanded = Object.fromEntries(
        Object.entries(expanded).filter(([uid]) => !revealOwnedExpansionUIDs.has(uid)),
      )
      revealOwnedExpansionUIDs = new Set()
    }
    if (temporaryRevealChain.length > 0) temporaryRevealChain = []
  }

  function selectNow(issue: KataTaskSummary) {
    clearTemporaryReveal()
    cancelPendingKeyboardSelect()
    onSelect(issue)
  }

  function openGraph(issue: KataTaskSummary, event: MouseEvent | KeyboardEvent) {
    event.preventDefault()
    event.stopPropagation()
    onOpenGraph?.(issue)
  }

  function restartKeyboardSelectTimer() {
    if (keyboardSelectTimer !== undefined) clearTimeout(keyboardSelectTimer)
    keyboardSelectTimer = setTimeout(() => {
      keyboardSelectTimer = undefined
      // A navigation key is still held: stay pending. The matching keyup
      // restarts the timer, so even a slow OS key-repeat never commits
      // intermediate rows mid-hold.
      if (heldNavKeys.size > 0) return
      commitKeyboardSelect()
    }, KEYBOARD_SELECT_DEBOUNCE_MS)
  }

  function commitKeyboardSelect() {
    const uid = pendingKeyboardSelectUID
    pendingKeyboardSelectUID = null
    if (!uid) return
    // Re-resolve at commit time: a live refresh inside the settle window
    // can drop the row, and selecting a vanished issue would surface an
    // error for something the user can no longer see.
    const issue = findIssueByUID(uid)
    if (issue) onSelect(issue)
  }

  function focusRow(target: HTMLElement | null) {
    if (!target) return
    target.focus()
    const uid = target.dataset.uid
    if (!uid || !findIssueByUID(uid)) return
    pendingKeyboardSelectUID = uid
    restartKeyboardSelectTimer()
  }

  // Window-level so a release outside the table (focus moved mid-hold)
  // can't strand a key in the held set and block selection forever.
  function handleWindowKeyup(event: KeyboardEvent) {
    if (!heldNavKeys.delete(event.code)) return
    if (
      heldNavKeys.size === 0 &&
      pendingKeyboardSelectUID !== null &&
      keyboardSelectTimer === undefined
    ) {
      restartKeyboardSelectTimer()
    }
  }

  // Keyups are lost entirely when the window loses focus mid-hold; treat
  // blur as releasing everything so the pending selection still settles.
  function handleWindowBlur() {
    heldNavKeys.clear()
    if (pendingKeyboardSelectUID !== null && keyboardSelectTimer === undefined) {
      restartKeyboardSelectTimer()
    }
  }

  function handleListKeydown(event: KeyboardEvent) {
    const target = event.target
    if (!(target instanceof HTMLElement) || !target.classList.contains('row')) return
    if (!tableBody) return
    if (event.metaKey || event.ctrlKey || event.altKey) return

    if (event.key.toLowerCase() === 'c') {
      const issue = target.dataset.uid ? findIssueByUID(target.dataset.uid) : undefined
      if (issue) {
        event.preventDefault()
        copyTaskID(issue)
      }
      return
    }

    const rows = Array.from(tableBody.querySelectorAll<HTMLElement>('button.row'))
    const idx = rows.indexOf(target)
    if (idx === -1) return

    let nextIdx: number | null = null
    switch (event.key) {
      case 'ArrowDown':
      case 'j':
        if (idx === rows.length - 1 && hasHiddenRows) {
          // Past the rendered prefix: render the next chunk, then move.
          event.preventDefault()
          heldNavKeys.add(event.code)
          showRows(renderedLimit + ROW_LIMIT_STEP)
          void tick().then(() => {
            const nextRows = Array.from(
              tableBody?.querySelectorAll<HTMLElement>('button.row') ?? [],
            )
            const at = nextRows.indexOf(target)
            if (at !== -1) focusRow(nextRows[at + 1] ?? null)
          })
          return
        }
        nextIdx = Math.min(rows.length - 1, idx + 1)
        break
      case 'ArrowUp':
      case 'k':
        nextIdx = Math.max(0, idx - 1)
        break
      case 'Home':
      case 'g':
        nextIdx = 0
        break
      case 'End':
      case 'G':
        if (hasHiddenRows) {
          // End means the last row of the whole list, so render all of it.
          event.preventDefault()
          heldNavKeys.add(event.code)
          showRows(Infinity)
          void tick().then(() => {
            const all = Array.from(tableBody?.querySelectorAll<HTMLElement>('button.row') ?? [])
            focusRow(all[all.length - 1] ?? null)
          })
          return
        }
        nextIdx = rows.length - 1
        break
      case 'ArrowRight': {
        const uid = target.dataset.uid
        if (uid && expanded[uid] !== true) {
          const issue = findIssueByUID(uid)
          if (issue && hasChildren(issue)) {
            event.preventDefault()
            void toggleExpand(issue, event)
          }
        }
        return
      }
      case 'ArrowLeft': {
        const uid = target.dataset.uid
        if (uid && expanded[uid] === true) {
          const issue = findIssueByUID(uid)
          if (issue) {
            event.preventDefault()
            void toggleExpand(issue, event)
          }
        }
        return
      }
      default:
        return
    }
    event.preventDefault()
    heldNavKeys.add(event.code)
    // Boundary keys (j on last, k on first, Home/End at the edge) can
    // resolve to the row already focused; skip the re-focus so we
    // don't double-fire the click handler and refetch the same issue.
    if (nextIdx === idx) return
    focusRow(rows[nextIdx] ?? null)
  }

  function findIssueByUID(uid: string): KataTaskSummary | undefined {
    const temporary = temporaryRevealChain.find((issue) => issue.uid === uid)
    if (temporary) return temporary
    for (const group of statusVisibleGroups) {
      const match = group.issues.find((issue) => issue.uid === uid)
      if (match) return match
    }
    const catalogIssue = catalogByUID.get(uid)
    return catalogIssue && issueMatchesStatusFilter(catalogIssue) ? catalogIssue : undefined
  }

  function unsortedVisibleChildren(issue: KataTaskSummary): KataTaskSummary[] {
    const children = childrenByParentUID.get(issue.uid) ?? []
    const successor = revealSuccessor(issue)
    const visible = children.filter(
      (child) => issueMatchesStatusFilter(child) || child.uid === successor?.uid,
    )
    if (successor && !visible.some((child) => child.uid === successor.uid)) {
      visible.push(successor)
    }
    return visible
  }

  function visibleChildren(issue: KataTaskSummary): KataTaskSummary[] {
    return sortIssues(unsortedVisibleChildren(issue))
  }

  $effect.pre(() => {
    void currentView
    void issueCatalog
    void scopedProjectName
    void statusFilter
    void readyIssueUIDs
    void resetGeneration

    const generation = ++anchorMeasurementGeneration
    const body = tableBody
    const nextSelectedIssueUID = selectedIssueUID

    if (!body || !nextSelectedIssueUID) return
    const selectedRow = rowElement(body, nextSelectedIssueUID)
    if (!selectedRow) return

    const bodyRect = body.getBoundingClientRect()
    const rowRect = selectedRow.getBoundingClientRect()
    if (rowRect.bottom <= bodyRect.top || rowRect.top >= bodyRect.bottom) return
    const selectedRowTop = rowRect.top

    void tick().then(() => {
      if (
        generation !== anchorMeasurementGeneration ||
        tableBody !== body ||
        selectedIssueUID !== nextSelectedIssueUID
      )
        return
      const refreshedSelectedRow = rowElement(body, nextSelectedIssueUID)
      if (!refreshedSelectedRow) return
      body.scrollTop += refreshedSelectedRow.getBoundingClientRect().top - selectedRowTop
    })

    return () => {
      if (anchorMeasurementGeneration === generation) anchorMeasurementGeneration += 1
    }
  })

  // Grow when the end sentinel comes within a few screens of the viewport.
  $effect(() => {
    const body = tableBody
    const sentinel = rowSentinel
    // A fresh observer reports the sentinel's current state, so a sentinel
    // that is still near the viewport after a chunk lands asks for another.
    void renderedLimit
    if (!body || !sentinel || typeof IntersectionObserver === 'undefined') return
    const observer = new IntersectionObserver(
      (entries) => {
        if (entries.some((entry) => entry.isIntersecting)) showRows(renderedLimit + ROW_LIMIT_STEP)
      },
      { root: body, rootMargin: '1500px 0px' },
    )
    observer.observe(sentinel)
    return () => observer.disconnect()
  })

  // Clear stale expansion before the reveal effect below so a snapshot that
  // changes structure can still restore its hidden selected ancestor chain.
  $effect(() => {
    if (lastResetGeneration === null) {
      lastResetGeneration = resetGeneration
      return
    }
    if (resetGeneration === lastResetGeneration) return
    lastResetGeneration = resetGeneration
    clearTemporaryReveal()
    expanded = {}
  })

  $effect(() => {
    if (!revealRequest) {
      clearTemporaryReveal()
      lastRevealGeneration = null
      return
    }
    if (revealRequest.generation === lastRevealGeneration) return
    clearTemporaryReveal()
    lastRevealGeneration = revealRequest.generation
    const revealChain = revealChainForStatus(revealRequest.chain)
    const restoreFocusedTarget =
      revealRequest.restoreFocus === true ||
      (typeof document !== 'undefined' &&
        document.activeElement instanceof HTMLElement &&
        document.activeElement.dataset.uid === revealRequest.uid)
    temporaryRevealChain = statusFilter === 'ready' || revealChain.length > 1 ? revealChain : []
    void (async () => {
      const request = revealRequest
      for (const issue of revealChain.slice(0, -1)) {
        if (revealRequest?.generation !== request.generation) return
        if (expanded[issue.uid] !== true) {
          expanded = { ...expanded, [issue.uid]: true }
          revealOwnedExpansionUIDs = new Set([...revealOwnedExpansionUIDs, issue.uid])
        }
      }
      await tick()
      if (revealRequest?.generation !== request.generation) return
      const targetRow = tableBody?.querySelector<HTMLElement>(
        `button.row[data-uid="${request.uid}"]`,
      )
      if (restoreFocusedTarget) targetRow?.focus({ preventScroll: true })
      targetRow?.scrollIntoView({ block: 'nearest' })
    })()
  })

  // A pending keyboard selection dies the moment the workspace starts
  // any navigation (view/scope/route/daemon change). Waiting for the
  // post-load list remount is too late: a held key released while the
  // new view's data is still in flight would commit against the old
  // view and its onSelect would supersede the in-progress navigation.
  let lastNavigationGeneration: number | null = null
  $effect(() => {
    if (lastNavigationGeneration !== null && navigationGeneration !== lastNavigationGeneration) {
      clearTemporaryReveal()
      cancelPendingKeyboardSelect()
    }
    lastNavigationGeneration = navigationGeneration
  })

  let lastListKey: string | null = null
  $effect(() => {
    if (lastListKey !== null && listKey !== lastListKey) {
      hoveredRowUID = null
      focusedRowUID = null
    }
    lastListKey = listKey
  })
</script>

<svelte:window onkeyup={handleWindowKeyup} onblur={handleWindowBlur} />

<section class="issue-list" aria-label="Issues">
  <div class="pane-header" class:empty-header={!!empty}>
    {#if empty}
      <PageHeader level={2} title={viewTitle(currentView)} />
    {:else}
      <PageHeader level={2} title={viewTitle(currentView)}>
        {#snippet trailing()}
          <span class="count"
            >{totalFilteredIssues()} {totalFilteredIssues() === 1 ? 'task' : 'tasks'}</span
          >
          {@render headerAccessory?.()}
        {/snippet}
        {#snippet actions()}
          {@render layoutControl?.()}
          {#if hasExpandableVisibleRows || hasAnyExpandedRows}
            <div class="tree-actions" aria-label="Task tree controls">
              <button
                class="tree-action"
                type="button"
                aria-label={allKnownExpandableRowsExpanded
                  ? 'Collapse all tasks'
                  : 'Expand all tasks'}
                title={allKnownExpandableRowsExpanded ? 'Collapse all tasks' : 'Expand all tasks'}
                disabled={allKnownExpandableRowsExpanded ? !hasAnyExpandedRows : false}
                onclick={allKnownExpandableRowsExpanded ? collapseAllVisible : expandAllVisible}
              >
                {#if allKnownExpandableRowsExpanded}
                  <ListChevronsDownUpIcon size={13} strokeWidth={2} />
                  <span class="action-label">Collapse all</span>
                {:else}
                  <ListChevronsUpDownIcon size={13} strokeWidth={2} />
                  <span class="action-label">Expand all</span>
                {/if}
              </button>
            </div>
          {/if}
          <ColumnPicker
            visibility={columnVisibility}
            columns={displayColumns}
            {splitDirection}
            {onSplitDirectionChange}
            onchange={setColumnVisibility}
          />
        {/snippet}
      </PageHeader>
    {/if}
    {#if loading}
      <span class="kit-sr-only" aria-live="polite">Loading snapshot</span>
    {/if}
  </div>
  {#if lead}
    <!-- The lead keeps its content height above a task list and scrolls when it outgrows the pane. -->
    <div class="lead" {@attach overlayScrollbars({ axis: 'y' })}>{@render lead()}</div>
  {/if}
  {#if empty}
    <div class="table-body" {@attach overlayScrollbars({ axis: 'both' })}>{@render empty()}</div>
  {:else}
    {#if toolbar}{@render toolbar()}{/if}

    <div
      bind:this={tableFrame}
      class="table"
      class:table--project-scoped={isProjectScoped}
      class:table--detail-beside={detailBeside}
      class:table--keep-owner-sort={effectiveSort?.key === 'owner' && columnVisibility.owner}
      style:--table-cols-wide={wideGridColumns}
      style:--table-cols-medium={mediumGridColumns}
      style:--table-cols-compact={compactGridColumns}
      style:--table-cols-narrow={narrowGridColumns}
      style:--table-cols-phone={phoneGridColumns}
    >
      <!-- The table-body is the keyboard-nav root: any row inside this
         container is reachable via ↓/↑ (j/k), Home/End (g/G), and
         ↔ to expand or collapse subtasks. -->
      <!-- svelte-ignore a11y_no_static_element_interactions -->
      <div
        class="table-body"
        bind:this={tableBody}
        onkeydown={handleListKeydown}
        {@attach overlayScrollbars({ axis: 'both', host: tableFrame, insetTop: tableHeader })}
      >
        {#snippet resizeHandle(column: KataOptionalTaskColumn | 'date' | 'closed', label: string)}
          <div class="column-resize" onfocusin={(event) => rememberColumnWidth(column, event)}>
            <SplitResizeHandle
              orientation="horizontal"
              variant="column"
              ariaLabel={`Resize ${label} column`}
              ariaValueMin={48}
              ariaValueMax={480}
              ariaValueNow={measuredColumnWidths[column] ??
                columnWidths[column] ??
                DEFAULT_COLUMN_WIDTHS[column]}
              keyboardStep={8}
              onResizeStart={(event) => beginColumnResize(column, event)}
              onResize={(event) => updateColumnWidth(column, event)}
              onResizeEnd={(event) => persistColumnWidth(column, event)}
            />
          </div>
        {/snippet}
        <div class="table-header" bind:this={tableHeader}>
          <div class="column-heading column-heading-title">
            {#if logbookView}
              <span class="col col-title col-static">Title</span>
            {:else}
              <button
                class="col col-title"
                type="button"
                aria-label={sortLabel('title', 'Title')}
                aria-pressed={sortIndicator('title') !== null}
                onclick={() => handleSortClick('title')}
              >
                <span>Title</span>
                {#if sortIndicator('title') === 'asc'}
                  <ChevronUpIcon size={11} strokeWidth={2} />
                {:else if sortIndicator('title') === 'desc'}
                  <ChevronDownIcon size={11} strokeWidth={2} />
                {/if}
              </button>
            {/if}
            {#if effectiveSort?.key === 'updated' || effectiveSort?.key === 'owner' || effectiveSort?.key === 'id'}
              {@const hint = SORT_HINTS[effectiveSort.key]}
              {@const ascending = effectiveSort.direction === 'asc'}
              <!-- Names the order when a narrow list hides the sorted column. -->
              <span class={`sort-hint sort-hint--${effectiveSort.key}`}>
                <span aria-hidden="true">{hint.label}</span>
                {#if ascending}
                  <ChevronUpIcon size={11} strokeWidth={2} aria-hidden="true" />
                {:else}
                  <ChevronDownIcon size={11} strokeWidth={2} aria-hidden="true" />
                {/if}
                <span class="kit-sr-only">
                  Sorted by {hint.label}, {ascending ? hint.asc : hint.desc}
                </span>
              </span>
            {/if}
          </div>
          {#each renderedColumns as column (column.kind === 'task' ? column.id : column.kind)}
            {#if column.kind === 'date'}
              <div class="column-heading">
                <button
                  class="col"
                  type="button"
                  aria-label={sortLabel('due', 'Date')}
                  aria-pressed={sortIndicator('due') !== null}
                  onclick={() => handleSortClick('due')}
                >
                  <span>Date</span>
                  {#if sortIndicator('due') === 'asc'}
                    <ChevronUpIcon size={11} strokeWidth={2} />
                  {:else if sortIndicator('due') === 'desc'}
                    <ChevronDownIcon size={11} strokeWidth={2} />
                  {/if}
                </button>{@render resizeHandle('date', 'Date')}
              </div>
            {:else if column.kind === 'closed'}
              <div class="column-heading">
                <span class="col col-static">
                  <span>Closed</span>
                  <ChevronDownIcon size={11} strokeWidth={2} aria-hidden="true" />
                  <span class="kit-sr-only">Sorted by Closed, newest first</span>
                </span>{@render resizeHandle('closed', 'Closed')}
              </div>
            {:else if column.kind === 'task'}
              {@const label =
                KATA_OPTIONAL_TASK_COLUMNS.find((item) => item.id === column.id)?.label ??
                column.id}
              <div class={`column-heading column-heading-${column.id}`}>
                {#if !logbookView && ['id', 'due', 'updated', 'priority', 'owner'].includes(column.id)}
                  <button
                    class={`col col-${column.id}`}
                    type="button"
                    aria-label={sortLabel(column.id as KataTaskSortKey, label)}
                    aria-pressed={sortIndicator(column.id as KataTaskSortKey) !== null}
                    onclick={() => handleSortClick(column.id as KataTaskSortKey)}
                  >
                    <span>{label}</span>
                    {#if sortIndicator(column.id as KataTaskSortKey) === 'asc'}
                      <ChevronUpIcon size={11} strokeWidth={2} />
                    {:else if sortIndicator(column.id as KataTaskSortKey) === 'desc'}
                      <ChevronDownIcon size={11} strokeWidth={2} />
                    {/if}
                  </button>
                {:else}
                  <span class="col col-static">{label}</span>
                {/if}
                {#if column.id !== 'project' || !detailBeside}
                  {@render resizeHandle(column.id, label)}
                {/if}
              </div>
            {/if}
          {/each}
        </div>

        <div
          class="table-rows"
          onpointerover={handleRowsPointerOver}
          onpointerleave={handleRowsPointerLeave}
          onfocusin={handleRowsFocusIn}
          onfocusout={handleRowsFocusOut}
        >
          {#if visibleRootIssues.length === 0}
            <EmptyState
              align="top"
              role="status"
              title={filtered ? 'No tasks match' : 'No tasks'}
              description={filtered ? 'Adjust the search or clear filters.' : ''}
            />
          {/if}

          {#if hasTemporaryReveal || isProjectScoped || shouldFlatten || currentView.name === 'inbox'}
            {#each renderedRoots as issue (issue.uid)}
              {@render row(issue)}
            {/each}
          {:else}
            {#each renderedGroups as group (group.id)}
              <section class="group" aria-labelledby={`group-${group.id}`}>
                <h3 class="group-title" id={`group-${group.id}`}>
                  {#if group.handoff}
                    <span class="handoff-avatars" aria-hidden="true">
                      <Avatar name={group.handoff.teammate} size={16} decorative />
                      <Avatar name={group.handoff.author} size={16} decorative />
                    </span>
                  {/if}
                  <span>{group.title}</span>
                  <span class="group-count">{group.total}</span>
                </h3>
                {#each group.issues as issue (issue.uid)}
                  {@render row(issue)}
                {/each}
              </section>
            {/each}
          {/if}
          {#if hasHiddenRows}
            <div class="row-sentinel" bind:this={rowSentinel} aria-hidden="true"></div>
          {/if}
        </div>
      </div>
    </div>
  {/if}
</section>

{#snippet row(issue: KataTaskSummary, depth = 0)}
  {@const priority = priorityLabel(issue.priority)}
  {@const deadline = deadlineDate(issue)}
  {@const date = dateView ? dateCell(issue) : null}
  {@const expandable = hasChildren(issue)}
  {@const isExpanded = expanded[issue.uid] === true}
  {@const titleId = `kata-issue-title-${issue.uid}`}
  {@const attention = attentionReasons(issue, viewer)}
  {@const showIDHover = hoveredRowUID === issue.uid || focusedRowUID === issue.uid}
  <div class="row-frame" data-row-uid={issue.uid} style:--task-depth={String(depth)}>
    <button
      class="row issue-row"
      class:row--child={depth > 0}
      class:selected={isSelected(issue)}
      aria-keyshortcuts="c"
      aria-current={isSelected(issue) ? 'true' : undefined}
      aria-expanded={expandable ? isExpanded : undefined}
      data-uid={issue.uid}
      data-list-key={listKey}
      onclick={() => selectNow(issue)}
    >
      <span class="cell cell-title">
        {#if expandable}
          <!-- A span (not a button) inside the row's outer <button> — nesting
               real interactives is invalid HTML. Clicks still toggle expand
               via the onclick handler; keyboard equivalents are ArrowRight
               and ArrowLeft handled at the table level. -->
          <span
            class="chevron"
            class:open={isExpanded}
            aria-hidden="true"
            onclick={(event) => toggleExpand(issue, event)}
          >
            <!-- Lucide chevron-right as static markup: a list renders one per
                 parent row, and a component per row costs more than cloning. -->
            <svg
              xmlns="http://www.w3.org/2000/svg"
              width="12"
              height="12"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              stroke-width="2"
              stroke-linecap="round"
              stroke-linejoin="round"
              class="lucide-icon lucide lucide-chevron-right"
              aria-hidden="true"><path d="m9 18 6-6-6-6" /></svg
            >
          </span>
        {:else}
          <span class="chevron chevron--placeholder" aria-hidden="true"></span>
        {/if}
        <span
          class="status-mark"
          class:status-mark--done={issue.status === 'closed' && issue.closed_reason === 'done'}
          class:status-mark--closed={issue.status === 'closed' && issue.closed_reason !== 'done'}
          aria-hidden="true"
        ></span>
        <span class="title-text" id={titleId}>{issue.title}</span>
        <!-- Needs attention groups rows by this reason, so its heading says it. -->
        {#if attention.length > 0 && currentView.name !== 'attention'}
          <span
            class={`attention-badge attention-${attention[0]!.kind}`}
            title={attention.map((reason) => reason.text).join('\n')}
            aria-hidden="true">{attentionBadgeLabels[attention[0]!.kind]}</span
          >
        {/if}
      </span>
      {#if visibleColumn.id}
        <span class="cell cell-id" title={issue.qualified_id}>{issue.short_id}</span>
      {/if}
      {#if visibleColumn.project}
        <span class="cell cell-project" title={issue.project_name}>
          <span class="project-mark" style:background={markColor(issue.project_name)}></span>
          {#if detailBeside}
            <span class="kit-sr-only">{issue.project_name}</span>
          {:else}
            <span class="project-name">{issue.project_name}</span>
          {/if}
        </span>
      {/if}
      {#if date}
        <span class="cell cell-date" class:cell-date--overdue={date.overdue} title={date.label}>
          {date.label}
        </span>
      {/if}
      {#if logbookView}
        <span class="cell cell-closed" title={issue.closed_at ?? ''}>
          {#if issue.status === 'closed'}{closedReasonLabel(issue.closed_reason)}{/if}
          {#if issue.closed_at}
            {shortDate(localDateString(new Date(issue.closed_at)), nowDate)}{/if}
        </span>
      {/if}
      {#if visibleColumn.due}
        <span
          class="cell cell-due"
          class:cell-date--overdue={Boolean(deadline && deadline < todayDate)}
          title={deadline ?? ''}
        >
          {#if deadline}{shortDate(deadline, nowDate)}{/if}
        </span>
      {/if}
      {#if visibleColumn.updated}
        <span class="cell cell-updated" title={issue.updated_at}>
          {relativeTime(issue.updated_at, nowDate)}
        </span>
      {/if}
      {#if visibleColumn.priority}
        <span class="cell cell-priority">
          {#if priority}
            <span class={`pri-pill priority-${issue.priority}`}>{priority}</span>
          {/if}
        </span>
      {/if}
      {#if visibleColumn.owner}
        <span class="cell cell-owner">
          {#if issue.owner}
            <Avatar name={issue.owner} size={18} decorative />
            <span>{issue.owner}</span>
          {/if}
        </span>
      {/if}
      {#if visibleColumn.blockedBy}
        {@const blockers = summarizeBlockedBy(issue.open_blocked_by, issue.qualified_id)}
        <span class="cell cell-blocked-by" title={blockers.title}>
          <span class="blocked-ids">{blockers.ids}</span>
          {#if blockers.more}<span class="blocked-more">{blockers.more}</span>{/if}
        </span>
      {/if}
      {#if visibleColumn.tags}
        <span class="cell cell-tags" title={issue.labels?.join(', ') ?? ''}>
          {#each issue.labels ?? [] as label (label)}
            <!-- The Review badge already shows needs-review. -->
            {#if label !== needsReviewLabel || !attention.some((reason) => reason.kind === 'needs-review')}
              <Chip size="xs" tone="muted">{label}</Chip>
            {/if}
          {/each}
        </span>
      {/if}
      <span class="kit-sr-only">
        {#each attention as reason (reason.text)}<span>{reason.text}. </span>{/each}
        <span>ID {issue.qualified_id}</span>
        <span>project: {issue.project_name}</span>
        {#if deadline}<span> · Due {shortDate(deadline, nowDate)}</span>{/if}
        {#if issue.owner}<span> · owner: {issue.owner}</span>{/if}
        {#if issue.priority !== undefined}<span> · priority: {issue.priority}</span>{/if}
      </span>
    </button>
    {#if onStatusAction}
      <button
        type="button"
        class="status-action"
        tabindex="-1"
        aria-label={`${issue.status === 'closed' ? 'Reopen' : 'Complete'} ${issue.short_id}`}
        onclick={() => onStatusAction?.(issue)}
      ></button>
    {/if}
    {#if showIDHover}
      <div class="id-hover">
        <CopyValue
          value={issue.short_id}
          label="task ID"
          ariaLabel={`Copy task ID ${issue.short_id}`}
        />
      </div>
    {/if}
    {#if onOpenGraph}
      <button
        type="button"
        class="graph-action"
        aria-label="Open reachable graph"
        aria-describedby={titleId}
        title="Open reachable graph"
        onclick={(event) => openGraph(issue, event)}
      >
        <!-- Lucide network as static markup: every row renders one, and a
             component per row costs more than cloning. -->
        <svg
          xmlns="http://www.w3.org/2000/svg"
          width="13"
          height="13"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          stroke-width="1.9"
          stroke-linecap="round"
          stroke-linejoin="round"
          class="lucide-icon lucide lucide-network"
          aria-hidden="true"
          ><rect x="16" y="16" width="6" height="6" rx="1" /><rect
            x="2"
            y="16"
            width="6"
            height="6"
            rx="1"
          /><rect x="9" y="2" width="6" height="6" rx="1" /><path
            d="M5 16v-3a1 1 0 0 1 1-1h12a1 1 0 0 1 1 1v3"
          /><path d="M12 12V8" /></svg
        >
      </button>
    {/if}
  </div>

  {#if isExpanded}
    {#if visibleChildren(issue).length === 0}
      <div class="children-status" style:--task-depth={String(depth + 1)}>No subtasks.</div>
    {:else}
      {#each visibleChildren(issue) as child (child.uid)}
        {@render row(child, depth + 1)}
      {/each}
    {/if}
  {/if}
{/snippet}

<style>
  .issue-list {
    min-width: 0;
    overflow: hidden;
    display: flex;
    flex-direction: column;
    background: var(--bg-surface);
    /* Establish a container so column visibility can respond to the
       pane's own width — the horizontal-split layout can leave the list
       under 400px even when the viewport is huge, and a viewport-based
       media query would miss that. */
    container-type: inline-size;
    container-name: list;
    /* The toolbar and headings sit this far inside the pane, and cells a
       further --row-inset; row highlights and the heading line span it. */
    --list-inset: 12px;
    --row-inset: 10px;
  }

  /* Controls sit 16px down at the detail pane's button height, so both
     panes' header buttons share one line. */
  .pane-header {
    box-sizing: border-box;
    display: flex;
    align-items: center;
    flex-shrink: 0;
    min-height: var(--layout-header-h);
    padding: 16px var(--list-inset) 8px var(--list-inset);
    background: var(--bg-surface);
  }

  .pane-header > :global(.kit-page-header) {
    flex: 1;
    align-items: center;
  }

  .pane-header.empty-header {
    padding: 0 16px;
  }

  .count {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-variant-numeric: tabular-nums;
  }

  .tree-actions {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-shrink: 0;
  }

  .tree-action {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: var(--space-2);
    height: 24px;
    padding: 0 8px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-surface);
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    font-weight: var(--font-weight-medium);
    white-space: nowrap;
    cursor: pointer;
  }

  .tree-action:hover:not(:disabled),
  .tree-action:focus-visible {
    border-color: var(--text-muted);
    color: var(--text-primary);
  }

  .tree-action:disabled {
    cursor: default;
    opacity: var(--opacity-disabled);
  }

  .table {
    flex: 1;
    min-height: 0;
    display: flex;
    flex-direction: column;
    overflow: hidden;
    --table-cols: var(--table-cols-wide);
    --table-gap: 14px;
    --table-min-width: 650px;
    --subtask-indent: 18px;
  }

  .table-header {
    position: sticky;
    top: 0;
    z-index: 3;
    display: grid;
    grid-template-columns: var(--table-cols);
    gap: var(--table-gap);
    width: 100%;
    min-width: var(--table-min-width);
    height: 32px;
    box-sizing: border-box;
    padding: 0 calc(var(--list-inset) + var(--row-inset)) 0 var(--list-inset);
    align-items: center;
    background: var(--bg-surface);
    border-bottom: 0;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-weight: var(--font-weight-medium);
  }

  .table-header::after {
    position: absolute;
    right: 0;
    bottom: 0;
    left: 0;
    height: 1px;
    background: var(--border-muted);
    content: '';
    pointer-events: none;
  }

  .column-heading {
    position: relative;
    display: flex;
    align-items: center;
    min-width: 0;
    height: 100%;
  }

  .column-heading-title {
    gap: var(--space-3);
  }

  /* Title starts over the row titles, past the chevron and status columns. */
  .column-heading-title .col {
    flex: 0 0 auto;
    padding-left: 40px;
  }

  .sort-hint {
    display: none;
    flex: none;
    align-items: center;
    gap: var(--space-1);
  }

  .column-resize {
    position: absolute;
    top: 0;
    right: -7px;
    bottom: 0;
    z-index: 4;
    display: flex;
    opacity: 0;
  }

  .column-heading:hover .column-resize,
  .column-heading:focus-within .column-resize {
    opacity: 1;
  }

  .col {
    display: inline-flex;
    align-items: center;
    gap: var(--space-1);
    min-width: 0;
    padding: 0;
    border: 0;
    background: transparent;
    color: inherit;
    font: inherit;
    text-align: left;
    cursor: pointer;
    border-radius: var(--radius-sm);
    transition: color 0.1s;
  }

  .col:hover,
  .col:focus-visible {
    color: var(--text-primary);
  }

  .col-static {
    cursor: default;
  }

  .col-static:hover {
    color: inherit;
  }

  .column-heading-project .col,
  .column-heading-id .col,
  .column-heading-owner .col,
  .column-heading-blockedBy .col,
  .column-heading-tags .col {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .column-heading-due .col,
  .column-heading-updated .col,
  .column-heading-priority .col {
    width: 100%;
  }

  .col-priority,
  .col-due,
  .col-updated {
    justify-content: flex-end;
    text-align: right;
  }

  .col-updated,
  .col-due {
    font-variant-numeric: tabular-nums;
  }

  .table--detail-beside .column-heading-project {
    visibility: hidden;
  }

  .lead {
    flex: 0 1 auto;
    min-height: 0;
    overflow-y: auto;
  }

  .table-body {
    /* Keeps the sticky header's z-index below the sidebar resize handle. */
    isolation: isolate;
    flex: 1;
    overflow: auto;
    padding: 0 0 12px;
  }

  .group {
    margin-top: 6px;
  }
  .row-sentinel {
    height: 1px;
  }

  .group:first-of-type {
    margin-top: 0;
  }

  .group-title {
    box-sizing: border-box;
    display: flex;
    align-items: center;
    gap: 8px;
    height: 36px;
    padding: 0 12px;
    color: var(--text-primary);
    font-size: var(--font-size-xs);
    font-weight: var(--font-weight-semibold);
    border-top: 1px solid var(--border-muted);
    margin-top: 4px;
  }

  .group:first-of-type .group-title {
    border-top: 0;
    margin-top: 0;
  }

  .group-count {
    color: var(--text-muted);
    font-variant-numeric: tabular-nums;
    font-weight: var(--font-weight-medium);
  }

  .handoff-avatars {
    display: inline-flex;
    align-items: center;
  }

  .handoff-avatars :global(.kit-avatar + .kit-avatar) {
    margin-left: -5px;
  }

  /* Highlights reach both edges of the row; padding keeps cells in place. */
  .row {
    width: calc(100% + 2 * var(--list-inset) + var(--row-inset));
    margin-left: calc(-1 * var(--list-inset));
    min-width: 0;
    grid-column: 1 / -1;
    grid-row: 1;
    display: grid;
    grid-template-columns: var(--table-cols);
    gap: var(--table-gap);
    align-items: center;
    height: 36px;
    min-height: 36px;
    box-sizing: border-box;
    padding: 0 calc(var(--list-inset) + var(--row-inset)) 0 var(--list-inset);
    border-radius: 0;
    text-align: left;
    border: 0;
    background: transparent;
    color: inherit;
    min-height: 30px;
    transition: background 0.08s;
  }

  .row-frame {
    position: relative;
    box-sizing: border-box;
    display: grid;
    grid-template-columns: var(--table-cols);
    gap: var(--table-gap);
    width: 100%;
    min-width: var(--table-min-width);
    height: 36px;
    padding: 0 calc(var(--list-inset) + var(--row-inset)) 0 var(--list-inset);
    /* Rows below the fold skip layout and paint until they scroll near, so a
       long list paints its first screen at once. */
    content-visibility: auto;
    contain-intrinsic-block-size: auto 36px;
  }

  .row-frame:hover .row:not(.selected, :focus-visible) {
    background: var(--bg-surface-hover);
  }

  .row.selected {
    background: color-mix(in srgb, var(--accent-blue) 12%, var(--bg-surface));
    border-top-left-radius: 0;
    border-bottom-left-radius: 0;
    box-shadow: inset 2px 0 0 var(--accent-blue);
    color: var(--text-primary);
  }

  .row:focus-visible {
    outline: none;
    background: color-mix(in srgb, var(--accent-blue) 16%, transparent);
  }

  .cell {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-size: var(--font-size-xs);
    color: var(--text-secondary);
  }

  .cell-id {
    color: var(--text-muted);
    font-family: var(--font-mono);
    font-variant-numeric: tabular-nums;
  }

  /* Muted ink falls below AA contrast on the selection tint. */
  .row.selected .cell:not(.cell-title),
  .row:focus-visible .cell:not(.cell-title) {
    color: var(--text-secondary);
  }

  .cell-title {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    white-space: nowrap;
  }

  /* An issue someone is waiting on: a small tinted badge after the title.
     The reasons are in the tooltip and the row's screen-reader text. */
  .attention-badge {
    flex: 0 0 auto;
    padding: 0 6px;
    border-radius: 999px;
    font-size: var(--font-size-xs);
    font-weight: var(--font-weight-semibold);
    line-height: 18px;
    white-space: nowrap;
    background: color-mix(in srgb, var(--accent-amber) 16%, transparent);
    /* 70% amber measured 4.44:1 in light mode; 60% clears AA. */
    color: color-mix(in srgb, var(--accent-amber) 60%, var(--text-primary));
  }

  .attention-stuck {
    background: color-mix(in srgb, var(--accent-red) 14%, transparent);
    color: color-mix(in srgb, var(--accent-red) 75%, var(--text-primary));
  }

  .attention-request {
    background: color-mix(in srgb, var(--accent-blue) 14%, transparent);
    color: color-mix(in srgb, var(--accent-blue) 75%, var(--text-primary));
  }

  .attention-needs-review {
    background: color-mix(in srgb, var(--accent-purple) 14%, transparent);
    color: color-mix(in srgb, var(--accent-purple) 70%, var(--text-primary));
  }

  .title-text {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .status-mark {
    display: inline-flex;
    flex: 0 0 14px;
    width: 14px;
    height: 14px;
    box-sizing: border-box;
    border: 1.5px solid var(--text-muted);
    border-radius: 50%;
    opacity: 0.45;
    transition: opacity 0.12s;
  }

  .status-action {
    position: absolute;
    left: calc(var(--list-inset) + 20px + var(--task-depth) * var(--subtask-indent));
    top: 11px;
    width: 14px;
    height: 14px;
    border: 0;
    border-radius: 50%;
    padding: 0;
    background: transparent;
    cursor: pointer;
  }

  .row-frame:hover .status-mark,
  .row:focus-visible .status-mark {
    opacity: 1;
  }

  .status-mark--done {
    border-color: var(--accent-green);
    background: var(--accent-green);
  }

  .status-mark--closed {
    border-color: var(--text-muted);
    background: var(--text-muted);
  }

  .chevron {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    flex-shrink: 0;
    width: 14px;
    height: 14px;
    border-radius: var(--radius-sm);
    color: var(--text-muted);
    transition:
      transform 0.1s,
      background 0.1s,
      color 0.1s;
  }

  .chevron:hover:not(.chevron--placeholder) {
    background: var(--bg-inset);
    color: var(--text-primary);
  }

  .chevron.open {
    transform: rotate(90deg);
    color: var(--accent-blue);
  }

  .chevron--placeholder {
    pointer-events: none;
  }

  .id-hover {
    grid-column: 1;
    grid-row: 1;
    z-index: 2;
    display: flex;
    align-items: center;
    justify-self: end;
    gap: 4px;
    padding-left: 6px;
    background: var(--bg-surface);
    color: var(--text-secondary);
    font-family: var(--font-mono);
    font-size: var(--font-size-xs);
    opacity: 0;
    pointer-events: none;
  }

  /* The ID covers the row's tail, so it carries the row's own fill. */
  .row-frame:hover .id-hover {
    background: var(--bg-surface-hover);
  }

  .row.selected ~ .id-hover {
    background: color-mix(in srgb, var(--accent-blue) 12%, var(--bg-surface));
  }

  .row:focus-visible ~ .id-hover {
    background: color-mix(in srgb, var(--accent-blue) 16%, var(--bg-surface));
  }

  .graph-action {
    position: absolute;
    top: 50%;
    right: 8px;
    transform: translateY(-50%);
    width: 22px;
    height: 22px;
    border-radius: var(--radius-sm);
    display: inline-flex;
    align-items: center;
    justify-content: center;
    padding: 0;
    border: 0;
    background: transparent;
    color: var(--text-muted);
    opacity: 0;
    pointer-events: none;
    cursor: pointer;
  }

  .id-hover:focus-within,
  .graph-action:focus-visible {
    opacity: 1;
    pointer-events: auto;
  }

  .graph-action:hover,
  .graph-action:focus-visible {
    background: var(--bg-inset);
    color: var(--accent-blue);
    outline: none;
  }

  /* On a touch screen, tapping a row triggers :hover and focuses it, so
     revealing on either would put these controls under the finger, where they
     take the tap meant to open the task. Without hover they appear only when
     focused themselves; they stay in the tab order either way. */
  @media (hover: hover) {
    .row-frame:hover .id-hover,
    .row-frame:focus-within .id-hover,
    .row-frame:hover .graph-action,
    .row-frame:focus-within .graph-action {
      opacity: 1;
      pointer-events: auto;
    }
  }

  .cell-priority {
    display: inline-flex;
    justify-content: flex-end;
    align-items: center;
  }

  .pri-pill {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    min-width: 24px;
    height: 17px;
    padding: 0 6px;
    border-radius: var(--radius-sm);
    background: var(--bg-inset);
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    font-weight: var(--font-weight-semibold);
    font-variant-numeric: tabular-nums;
  }

  .priority-0 {
    background: color-mix(in srgb, var(--accent-red) 14%, transparent);
    color: var(--accent-red);
  }

  .priority-1 {
    background: color-mix(in srgb, var(--accent-amber) 14%, transparent);
    color: var(--accent-amber);
  }

  .priority-2 {
    background: var(--bg-inset);
    color: var(--text-secondary);
  }

  /* Every metadata cell holds at the base 12px set on .cell — only
     the title (13px) climbs above the row baseline. Color carries the
     hierarchy: muted for low-signal columns, secondary for owner,
     primary for the title. */
  .cell-tags {
    display: flex;
    align-items: center;
    gap: 4px;
  }

  .cell-tags :global(.kit-chip) {
    flex: 0 0 auto;
  }

  .cell-project {
    display: flex;
    align-items: center;
    gap: 6px;
  }

  .project-mark {
    flex: 0 0 10px;
    width: 10px;
    height: 10px;
    border-radius: 3px;
  }

  .project-name {
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .cell-owner {
    display: flex;
    align-items: center;
    gap: 6px;
    color: var(--text-secondary);
  }

  .cell-date,
  .cell-closed {
    color: var(--text-secondary);
    font-variant-numeric: tabular-nums;
  }

  /* The +N stays visible: only the ID list ellipsizes. */
  .cell-blocked-by {
    display: flex;
    gap: 4px;
  }

  .blocked-ids {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .blocked-more {
    flex-shrink: 0;
  }

  .cell-due,
  .cell-updated {
    color: var(--text-muted);
    font-variant-numeric: tabular-nums;
    text-align: right;
  }

  .cell-date--overdue,
  .row.selected .cell-date--overdue,
  .row:focus-visible .cell-date--overdue {
    color: var(--accent-red);
  }

  .row--child .cell-title {
    padding-left: calc(var(--task-depth, 1) * var(--subtask-indent));
  }

  /* Starts under the parent's status circle, one level up. */
  .children-status {
    padding: 4px 14px 4px
      calc(var(--list-inset) + 20px + (var(--task-depth) - 1) * var(--subtask-indent));
    color: var(--text-muted);
    font-size: var(--font-size-2xs);
    font-style: italic;
  }

  /* The list can narrow inside a side-by-side layout while the window stays wide. */
  @container list (max-width: 880px) {
    .column-heading-tags,
    .cell-tags {
      display: none;
    }

    .table {
      --table-cols: var(--table-cols-medium);
      --table-min-width: 520px;
    }
  }

  @container list (max-width: 680px) {
    .column-heading-blockedBy,
    .cell-blocked-by,
    .table:not(.table--keep-owner-sort) .column-heading-owner,
    .table:not(.table--keep-owner-sort) .cell-owner {
      display: none;
    }

    .table {
      --table-cols: var(--table-cols-compact);
      --table-gap: 12px;
      --table-min-width: 430px;
    }

    .table.table--keep-owner-sort {
      --table-min-width: 500px;
    }
  }

  @container list (max-width: 420px) {
    .pane-header :global(.action-label) {
      display: none;
    }
  }

  /* The hover graph shortcut would cover the priority column here; the
     detail pane's graph action stays available. */
  @container list (max-width: 520px) {
    .column-heading-updated,
    .cell-updated,
    .graph-action,
    /* The title needs the room; the row's screen-reader text keeps the reason. */
    .attention-badge {
      display: none;
    }

    .sort-hint--updated {
      display: inline-flex;
    }

    .table {
      --table-cols: var(--table-cols-narrow);
      --table-gap: 10px;
      --table-min-width: 400px;
    }
  }

  /* Project shrinks to its color; the row's screen-reader text keeps the name. */
  @container list (max-width: 440px) {
    /* The Title indent gives way only when the sort name needs its room. */
    .column-heading-title::before {
      flex: 0 1 40px;
      margin-right: calc(-1 * var(--space-3));
      content: '';
    }

    .column-heading-title .col {
      padding-left: 0;
    }

    .project-name,
    .column-heading-id,
    .cell-id,
    .column-heading-owner,
    .cell-owner,
    .column-resize {
      display: none;
    }

    .sort-hint--owner,
    .sort-hint--id {
      display: inline-flex;
    }

    .column-heading-project {
      visibility: hidden;
    }

    /* The second selector outranks the Owner sort's wider minimum. */
    .table,
    .table.table--keep-owner-sort {
      --table-cols: var(--table-cols-phone);
      --subtask-indent: 6px;
      --table-min-width: min-content;
    }
  }
</style>
