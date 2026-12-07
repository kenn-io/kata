import type {
  KataProjectSummary,
  KataTaskSearchFilters,
  KataTaskSummary,
  KataTaskViewName,
  KataTaskViewResponse,
} from './types'
import { hasAttention, type AttentionViewer } from './attention'
import { localDateString } from './dates'
import { buildKataTaskView, kataViewIncludesDates } from './view'

export interface KataAreaSummary {
  name: string
  projects: KataProjectSummary[]
}

export interface KataCurrentView {
  name: KataTaskViewName
  groups: KataTaskViewResponse['groups']
  fetched_at?: string | undefined
}

export interface ProjectKataWorkspaceViewOptions {
  view: KataTaskViewName
  filters: KataTaskSearchFilters
  snapshot: {
    projects: readonly KataProjectSummary[]
    fetched_at: string
  }
  issues: readonly KataTaskSummary[]
  today?: string | undefined
  viewer?: AttentionViewer | undefined
}

function defaultStatusForView(view: KataTaskViewName): KataTaskSearchFilters['status'] {
  return view === 'logbook' ? 'closed' : 'open'
}

function statusChangesViewMembership(
  view: KataTaskViewName,
  filters: KataTaskSearchFilters,
): boolean {
  // Only open issues need attention, so no status filter widens that view.
  if (view === 'attention') return false
  return (
    filters.status !== defaultStatusForView(view) &&
    !(filters.status === 'ready' && view !== 'logbook')
  )
}

export function defaultKataTaskSearchFilters(
  view: KataTaskViewName = 'all',
): KataTaskSearchFilters {
  return {
    scope: { kind: 'all' },
    status: defaultStatusForView(view),
    owner: '',
    label: '',
    query: '',
    relationships: [],
  }
}

const defaultArea = 'Projects'

// Projects without an area (or with the retired "Unfiled" label) share one
// default group.
function projectArea(project: KataProjectSummary): string {
  const area = project.metadata.area?.trim()
  return area && area !== 'Unfiled' ? area : defaultArea
}

function compareProjectOrder(a: KataProjectSummary, b: KataProjectSummary): number {
  const leftOrder = a.metadata.sidebar_order ?? Number.MAX_SAFE_INTEGER
  const rightOrder = b.metadata.sidebar_order ?? Number.MAX_SAFE_INTEGER
  if (leftOrder !== rightOrder) return leftOrder - rightOrder
  return a.name.localeCompare(b.name)
}

export function deriveKataAreas(projects: readonly KataProjectSummary[]): KataAreaSummary[] {
  const groups = new Map<string, KataProjectSummary[]>()
  for (const project of projects) {
    const area = projectArea(project)
    groups.set(area, [...(groups.get(area) ?? []), project])
  }

  const preferred = ['Personal', 'Work', defaultArea]
  return [...groups.entries()]
    .sort(([left], [right]) => {
      const leftIndex = preferred.indexOf(left)
      const rightIndex = preferred.indexOf(right)
      if (leftIndex !== -1 || rightIndex !== -1) {
        return (
          (leftIndex === -1 ? Number.MAX_SAFE_INTEGER : leftIndex) -
          (rightIndex === -1 ? Number.MAX_SAFE_INTEGER : rightIndex)
        )
      }
      return left.localeCompare(right)
    })
    .map(([name, areaProjects]) => ({
      name,
      projects: [...areaProjects].sort(compareProjectOrder),
    }))
}

export function projectKataWorkspaceView(
  options: ProjectKataWorkspaceViewOptions,
): KataTaskViewResponse {
  const today = options.today ?? localDateString()
  const issues = options.issues
    .filter(
      (issue) =>
        options.filters.scope.kind !== 'project' ||
        issue.project_uid === options.filters.scope.project_uid,
    )
    .filter((issue) => kataViewIncludesDates(options.view, issue, today))
    .filter((issue) => options.view !== 'attention' || hasAttention(issue, options.viewer))
    .map((issue) => ({ ...issue }))
  if (statusChangesViewMembership(options.view, options.filters)) {
    return {
      view: options.view,
      groups: issues.length > 0 ? [{ id: 'search-results', title: 'Results', issues }] : [],
      fetched_at: options.snapshot.fetched_at,
    }
  }

  return buildKataTaskView({
    view: options.view,
    issues,
    projects: options.snapshot.projects.map((project) => ({ ...project })),
    today,
    fetched_at: options.snapshot.fetched_at,
    viewer: options.viewer,
  })
}
