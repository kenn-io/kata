import { authorName } from '@kenn-io/kata-ui'

import { buildAttentionGroups, type AttentionViewer } from './attention'
import type { UISnapshot } from '../state/snapshot'
import { localDateString, readableDay } from './dates'
import type {
  KataProjectSummary,
  KataTaskGroup,
  KataTaskSummary,
  KataTaskViewName,
  KataTaskViewResponse,
} from './types'

interface BuildKataTaskViewOptions {
  view: KataTaskViewName
  issues: KataTaskSummary[]
  projects: KataProjectSummary[]
  today?: string
  fetched_at?: string
  viewer?: AttentionViewer | undefined
}

type ProjectLookup = Map<string, KataProjectSummary>

export function httpURL(value: unknown): string | undefined {
  if (typeof value !== 'string') return undefined
  try {
    const url = new URL(value)
    if ((url.protocol === 'http:' || url.protocol === 'https:') && !url.username && !url.password)
      return url.href
  } catch {
    return undefined
  }
  return undefined
}

export function agendaDateTitle(date: string, today: string): string {
  if (date === today) return 'Today'
  const [year, month, day] = date.split('-').map(Number) as [number, number, number]
  return new Date(year, month - 1, day).toLocaleDateString('en-US', {
    weekday: 'short',
    month: 'short',
    day: 'numeric',
    ...(date.slice(0, 4) !== today.slice(0, 4) ? { year: 'numeric' } : {}),
  })
}

export function closedReasonLabel(reason: KataTaskSummary['closed_reason']): string | undefined {
  switch (reason) {
    case 'done':
      return 'Done'
    case 'wontfix':
      return "Won't do"
    case 'duplicate':
      return 'Duplicate'
    case 'superseded':
      return 'Superseded'
    case 'audit-no-change':
      return 'No change needed'
    default:
      return undefined
  }
}

type TaskDates = Pick<KataTaskSummary, 'scheduled_on_date' | 'deadline_on_date' | 'metadata'>

// The server leaves out a date that it cannot read, so the saved value counts
// only when it is readable here too.
export function scheduledDate(issue: TaskDates): string | undefined {
  return issue.scheduled_on_date ?? readableDay(issue.metadata.scheduled_on)
}

export function deadlineDate(issue: TaskDates): string | undefined {
  return issue.deadline_on_date ?? readableDay(issue.metadata.deadline_on)
}

/** The start date for the task's own page, where an unreadable one can be replaced. */
export function savedScheduledDate(issue: TaskDates): string | undefined {
  return scheduledDate(issue) ?? savedText(issue.metadata.scheduled_on)
}

/** The due date for the task's own page, where an unreadable one can be replaced. */
export function savedDeadlineDate(issue: TaskDates): string | undefined {
  return deadlineDate(issue) ?? savedText(issue.metadata.deadline_on)
}

function savedText(value: unknown): string | undefined {
  return typeof value === 'string' ? value.slice(0, 10) : undefined
}

/**
 * Date membership for views assembled from the all-open collection. It
 * ignores status so explicit status filters still apply to the same set.
 * Inbox follows Kata's tickler rule: a future start date holds an issue back
 * until that day, while deadlines never hide work.
 */
export function kataViewIncludesDates(
  view: KataTaskViewName,
  issue: TaskDates,
  today: string,
): boolean {
  if (view === 'scheduled') return Boolean(scheduledDate(issue) || deadlineDate(issue))
  if (view === 'inbox') {
    const scheduledOn = scheduledDate(issue)
    return scheduledOn === undefined || scheduledOn <= today
  }
  return true
}

export function newestTopLevel(page: UISnapshot, inbox: boolean): UISnapshot | undefined {
  const today = localDateString()
  const hidden = new Set<string>()
  for (const link of page.collection_links) {
    if (link.type !== 'parent' || link.to_status !== 'open') continue
    hidden.add(link.from_issue_uid)
  }
  const collection = page.collection.filter(
    (issue) => !hidden.has(issue.uid) && (!inbox || kataViewIncludesDates('inbox', issue, today)),
  )
  return collection.length ? { ...page, collection } : undefined
}

const defaultCollator = new Intl.Collator()

function compareIssues(a: KataTaskSummary, b: KataTaskSummary): number {
  const ap = a.priority ?? Number.MAX_SAFE_INTEGER
  const bp = b.priority ?? Number.MAX_SAFE_INTEGER
  if (ap !== bp) return ap - bp
  const title = defaultCollator.compare(a.title, b.title)
  if (title !== 0) return title
  return defaultCollator.compare(a.uid, b.uid)
}

// Issues without a deadline sort after those with one.
function compareByDeadline(a: KataTaskSummary, b: KataTaskSummary): number {
  const ad = deadlineDate(a) ?? '9999-12-31'
  const bd = deadlineDate(b) ?? '9999-12-31'
  if (ad !== bd) return defaultCollator.compare(ad, bd)
  return compareIssues(a, b)
}

function projectLookup(projects: KataProjectSummary[]): ProjectLookup {
  return new Map(projects.map((project) => [project.uid, project]))
}

function projectTitle(issue: KataTaskSummary, projects: ProjectLookup): string {
  return projects.get(issue.project_uid)?.name || issue.project_name || issue.project_uid
}

function groupByProject(issues: KataTaskSummary[], projects: ProjectLookup): KataTaskGroup[] {
  const groups = new Map<string, KataTaskGroup>()
  for (const issue of issues) {
    const group = groups.get(issue.project_uid) ?? {
      id: issue.project_uid,
      title: projectTitle(issue, projects),
      issues: [],
    }
    group.issues.push(issue)
    groups.set(issue.project_uid, group)
  }

  return [...groups.values()]
    .map((group) => ({ ...group, issues: [...group.issues].sort(compareIssues) }))
    .sort((a, b) => {
      const title = defaultCollator.compare(a.title, b.title)
      if (title !== 0) return title
      return defaultCollator.compare(a.id, b.id)
    })
}

function buildToday(issues: KataTaskSummary[], today: string): KataTaskGroup[] {
  const groups: KataTaskGroup[] = [
    { id: 'overdue', title: 'Overdue', issues: [] },
    { id: 'today', title: 'Today', issues: [] },
    { id: 'evening', title: 'This evening', issues: [] },
  ]

  for (const issue of issues) {
    if (issue.status !== 'open') continue
    const scheduledOn = scheduledDate(issue)
    const deadlineOn = deadlineDate(issue)
    const scheduledDue = scheduledOn !== undefined && scheduledOn <= today
    const deadlineDue = deadlineOn !== undefined && deadlineOn <= today
    if (!scheduledDue && !deadlineDue) continue

    if (
      (deadlineOn !== undefined && deadlineOn < today) ||
      (scheduledOn !== undefined && scheduledOn < today)
    ) {
      groups[0]!.issues.push(issue)
    } else if (issue.metadata.today_bucket === 'evening') {
      groups[2]!.issues.push(issue)
    } else {
      groups[1]!.issues.push(issue)
    }
  }

  return groups
    .map((group) => ({ ...group, issues: [...group.issues].sort(compareIssues) }))
    .filter((group) => group.issues.length > 0)
}

function buildInbox(issues: KataTaskSummary[], today: string): KataTaskGroup[] {
  const inboxIssues = issues
    .filter((issue) => issue.status === 'open' && kataViewIncludesDates('inbox', issue, today))
    .sort(compareIssues)
  return inboxIssues.length > 0 ? [{ id: 'inbox', title: 'Inbox', issues: inboxIssues }] : []
}

const teammateHandlePattern = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/

function buildDelegated(issues: KataTaskSummary[]): KataTaskGroup[] {
  const groups = new Map<string, KataTaskGroup>()
  for (const issue of issues) {
    const teammate = issue.metadata.teammate
    if (
      issue.status !== 'open' ||
      typeof teammate !== 'string' ||
      !teammateHandlePattern.test(teammate)
    ) {
      continue
    }
    const attribution = `${authorName(issue.author)}/${teammate}`
    const group = groups.get(attribution) ?? {
      id: attribution,
      title: `${teammate} for ${authorName(issue.author)}`,
      handoff: { teammate, author: authorName(issue.author) },
      issues: [],
    }
    group.issues.push(issue)
    groups.set(attribution, group)
  }

  return [...groups.values()]
    .map((group) => ({ ...group, issues: [...group.issues].sort(compareIssues) }))
    .sort((a, b) => a.title.localeCompare(b.title) || a.id.localeCompare(b.id))
}

function buildAll(issues: KataTaskSummary[], projects: ProjectLookup): KataTaskGroup[] {
  return groupByProject(
    issues.filter((issue) => issue.status === 'open'),
    projects,
  )
}

// Scheduled folds start dates and deadlines into one agenda. A missed deadline
// is overdue; otherwise an issue sits on its earliest date, and a start date
// that has already passed means the work is actionable today.
function buildScheduled(issues: KataTaskSummary[], today: string): KataTaskGroup[] {
  const overdue: KataTaskGroup = { id: 'overdue', title: 'Overdue', issues: [] }
  const dueToday: KataTaskGroup = { id: 'today', title: 'Today', issues: [] }
  const futureByDate = new Map<string, KataTaskGroup>()

  for (const issue of issues) {
    if (issue.status !== 'open') continue
    const scheduledOn = scheduledDate(issue)
    const deadlineOn = deadlineDate(issue)
    if (!kataViewIncludesDates('scheduled', issue, today)) continue
    const dates = [scheduledOn, deadlineOn].filter((date): date is string => Boolean(date))

    if (deadlineOn !== undefined && deadlineOn < today) {
      overdue.issues.push(issue)
      continue
    }
    const keyDate = dates.sort()[0]!
    if (keyDate <= today) {
      dueToday.issues.push(issue)
      continue
    }
    const group = futureByDate.get(keyDate) ?? {
      id: keyDate,
      title: agendaDateTitle(keyDate, today),
      issues: [],
    }
    group.issues.push(issue)
    futureByDate.set(keyDate, group)
  }

  const pinned = [overdue, dueToday].map((group) => ({
    ...group,
    issues: [...group.issues].sort(compareByDeadline),
  }))
  const future = [...futureByDate.values()]
    .map((group) => ({ ...group, issues: [...group.issues].sort(compareIssues) }))
    .sort((a, b) => a.id.localeCompare(b.id))
  return [...pinned, ...future].filter((group) => group.issues.length > 0)
}

function buildLogbook(issues: KataTaskSummary[], today: string): KataTaskGroup[] {
  const groups = new Map<string, KataTaskGroup>()
  for (const issue of issues) {
    if (issue.status !== 'closed') continue
    const closedAt = issue.closed_at && new Date(issue.closed_at)
    const closedOn =
      closedAt && !Number.isNaN(closedAt.getTime()) ? localDateString(closedAt) : undefined
    if (!closedOn) continue

    const group = groups.get(closedOn) ?? {
      id: closedOn,
      title: agendaDateTitle(closedOn, today),
      issues: [],
    }
    group.issues.push(issue)
    groups.set(closedOn, group)
  }

  return [...groups.values()]
    .map((group) => ({ ...group, issues: [...group.issues].sort(compareIssues) }))
    .sort((a, b) => b.id.localeCompare(a.id))
}

export function buildKataTaskView(options: BuildKataTaskViewOptions): KataTaskViewResponse {
  const today = options.today ?? localDateString()
  const projects = projectLookup(options.projects)
  let groups: KataTaskGroup[]

  switch (options.view) {
    case 'today':
      groups = buildToday(options.issues, today)
      break
    case 'inbox':
      groups = buildInbox(options.issues, today)
      break
    case 'delegated':
      groups = buildDelegated(options.issues)
      break
    case 'scheduled':
      groups = buildScheduled(options.issues, today)
      break
    case 'all':
      groups = buildAll(options.issues, projects)
      break
    case 'logbook':
      groups = buildLogbook(options.issues, today)
      break
    case 'attention':
      groups = buildAttentionGroups(options.issues, options.viewer)
      break
  }

  return {
    view: options.view,
    groups,
    fetched_at: options.fetched_at ?? new Date().toISOString(),
  }
}
