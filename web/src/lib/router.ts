import { applicationRoutePath } from './applicationBase'
import { parseCronRoute, writeCronRoute, type CronRouteState } from './cron/route'

export const systemViews = [
  'inbox',
  'today',
  'delegated',
  'scheduled',
  'attention',
  'all-open',
  'logbook',
] as const

export type SystemView = (typeof systemViews)[number]
export type DaemonView = 'settings' | 'cron'
export type SettingsSection = 'appearance' | 'backups' | 'attachments' | 'search' | 'access'
export type SettingsSectionID = SettingsSection

export interface ShareableFilters {
  status: string[]
  owner: string[]
  label: string[]
  relationship: string[]
  text?: string
}

interface RouteBase {
  filters: ShareableFilters
}

export type KataRoute =
  | (RouteBase & {
      kind: 'kata'
      view?: SystemView | DaemonView
      section?: SettingsSection
      /** The Cron page's tab and filters, on `view=cron`. */
      cron?: CronRouteState
      projectUID?: string
      issueUID?: string
      link?: { scope?: string; issue: string }
      graph: boolean
      /** Column board instead of the list; an issue opens in a drawer. */
      board?: true
    })
  | {
      kind: 'route-error'
      path: string
      reason: 'path' | 'view' | 'project_uid' | 'issue_uid'
      searchRef?: string
    }

export function parseRoute(url: URL, routePath = applicationRoutePath()): KataRoute {
  const filters = parseFilters(url.searchParams)
  if (normalizeRoutePath(url.pathname) !== normalizeRoutePath(routePath)) {
    return { kind: 'route-error', path: url.pathname, reason: 'path' }
  }
  const view = url.searchParams.get('view')?.trim()
  if (view === 'credentials' || view === 'settings') {
    const section = url.searchParams.get('section')
    return {
      kind: 'kata',
      view: 'settings',
      ...(view === 'credentials'
        ? { section: 'access' as const }
        : isSettingsSection(section)
          ? { section }
          : {}),
      graph: false,
      filters: { status: [], owner: [], label: [], relationship: [] },
    }
  }
  if (view === 'cron') {
    return {
      kind: 'kata',
      view: 'cron',
      cron: parseCronRoute(url.searchParams),
      graph: false,
      filters: { status: [], owner: [], label: [], relationship: [] },
    }
  }
  if (view && !isSystemView(view)) {
    return { kind: 'route-error', path: url.pathname + url.search, reason: 'view' }
  }
  const normalizedView = view && isSystemView(view) ? view : undefined
  const scope = url.searchParams.get('scope') || undefined
  const issue = url.searchParams.get('issue') || undefined
  const board = url.searchParams.get('layout') === 'board'
  if (
    issue &&
    ((scope && !validUID(scope)) || !validUID(issue)) &&
    (scope || issue.includes('#'))
  ) {
    return {
      kind: 'kata',
      ...(normalizedView ? { view: normalizedView } : {}),
      link: { ...(scope ? { scope } : {}), issue },
      graph: !board && url.searchParams.get('graph') === '1',
      ...(board ? { board: true as const } : {}),
      filters,
    }
  }
  const projectUID = scope?.trim()
  if (projectUID && !validUID(projectUID)) {
    return { kind: 'route-error', path: url.pathname + url.search, reason: 'project_uid' }
  }
  const issueUID = issue?.trim()
  if (issueUID && !validUID(issueUID)) {
    const routeError: Extract<KataRoute, { kind: 'route-error' }> = {
      kind: 'route-error',
      path: url.pathname + url.search,
      reason: 'issue_uid',
    }
    if (issueUID.length > 0 && issueUID.length < 26) routeError.searchRef = issueUID
    return routeError
  }
  return {
    kind: 'kata',
    ...(normalizedView ? { view: normalizedView } : {}),
    ...(projectUID ? { projectUID } : {}),
    ...(issueUID ? { issueUID } : {}),
    graph: !board && Boolean(issueUID) && url.searchParams.get('graph') === '1',
    ...(board ? { board: true as const } : {}),
    filters,
  }
}

export function serializeRoute(route: KataRoute, routePath = applicationRoutePath()): string {
  if (route.kind === 'route-error') return route.path
  const query = new URLSearchParams()
  if (route.view) query.set('view', route.view)
  if (route.view === 'settings' && route.section) query.set('section', route.section)
  if (route.view === 'cron' && route.cron) writeCronRoute(query, route.cron)
  const scope = route.link ? route.link.scope : route.projectUID
  const issue = route.link ? route.link.issue : route.issueUID
  if (scope) query.set('scope', scope)
  if (issue) query.set('issue', issue)
  if (route.graph && (route.link || route.issueUID) && !route.board) query.set('graph', '1')
  if (route.board) query.set('layout', 'board')
  for (const [name, values] of [
    ['label', route.filters.label],
    ['owner', route.filters.owner],
    ['relationship', route.filters.relationship],
    ['status', route.filters.status],
  ] as const) {
    for (const value of sortedUnique(values)) query.append(name, value)
  }
  if (route.filters.text) query.set('text', route.filters.text)
  const encoded = query.toString()
  return encoded ? `${routePath}?${encoded}` : routePath
}

function normalizeRoutePath(value: string): string {
  return value.length > 1 ? value.replace(/\/+$/, '') : value
}

function parseFilters(query: URLSearchParams): ShareableFilters {
  const filters: ShareableFilters = {
    status: sortedUnique(query.getAll('status')),
    owner: sortedUnique(query.getAll('owner')),
    label: sortedUnique(query.getAll('label')),
    relationship: sortedUnique(query.getAll('relationship')),
  }
  const text = query.get('text')?.trim()
  if (text) filters.text = text
  return filters
}

function sortedUnique(values: readonly string[]): string[] {
  return [...new Set(values.map((value) => value.trim()).filter(Boolean))].sort()
}

function isSystemView(value: string | undefined): value is SystemView {
  return systemViews.includes(value as SystemView)
}

function isSettingsSection(value: string | null): value is SettingsSection {
  return (
    value === 'appearance' ||
    value === 'backups' ||
    value === 'attachments' ||
    value === 'search' ||
    value === 'access'
  )
}

export function validUID(value: string): boolean {
  return /^[0-7][0-9A-HJKMNP-TV-Z]{25}$/.test(value)
}

export function screenNameForRoute(route: KataRoute): string | undefined {
  if (route.kind === 'route-error') return undefined
  if (route.view === 'settings' || route.view === 'cron') return route.view
  if (route.issueUID) return route.graph ? 'graph' : 'issue'
  if (route.board) return 'board'
  if (route.view) return route.view === 'all-open' ? 'issues' : route.view
  return route.projectUID ? 'issues' : 'inbox'
}
