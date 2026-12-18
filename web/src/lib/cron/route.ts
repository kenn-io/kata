import { validUID } from '../router'

export const cronTabs = ['jobs', 'runs', 'workflows'] as const
export type CronTab = (typeof cronTabs)[number]
export const cronRunStatuses = [
  'running',
  'succeeded',
  'failed',
  'unknown',
  'cancelled',
  'skipped',
] as const

/** The Cron page's address state: which tab, and what it is filtered to. */
export interface CronRouteState {
  tab: CronTab
  projectUIDs: string[]
  statuses: string[]
  /** Runs only: the one job whose runs are listed. */
  jobUID?: string
}

export function defaultCronRoute(): CronRouteState {
  return { tab: 'jobs', projectUIDs: [], statuses: [] }
}

/** Statuses a tab can filter by; only Jobs has runs that never happened. */
export function cronStatusesFor(tab: CronTab): string[] {
  return tab === 'jobs' ? [...cronRunStatuses, 'never_ran'] : [...cronRunStatuses]
}

function unique(values: string[]): string[] {
  return [...new Set(values.map((value) => value.trim()).filter(Boolean))].sort()
}

export function parseCronRoute(query: URLSearchParams): CronRouteState {
  const tab = query.get('cron_tab')
  const state: CronRouteState = {
    ...defaultCronRoute(),
    tab: tab === 'runs' || tab === 'workflows' ? tab : 'jobs',
  }
  state.projectUIDs = unique(query.getAll('cron_project')).filter(validUID)
  const allowed = cronStatusesFor(state.tab)
  state.statuses =
    state.tab === 'workflows'
      ? []
      : unique(query.getAll('cron_status')).filter((s) => allowed.includes(s))
  const job = query.get('cron_job')
  if (state.tab === 'runs' && job && validUID(job)) state.jobUID = job
  return state
}

export function writeCronRoute(query: URLSearchParams, state: CronRouteState): void {
  if (state.tab !== 'jobs') query.set('cron_tab', state.tab)
  for (const value of unique(state.projectUIDs)) query.append('cron_project', value)
  for (const value of unique(state.statuses)) query.append('cron_status', value)
  if (state.jobUID) query.set('cron_job', state.jobUID)
}
