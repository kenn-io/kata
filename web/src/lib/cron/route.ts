import { ListAllCronJobsStatusItem, ListAllCronRunsStatusItem } from '../api/generated/models'
import { validUID } from '../router'

export const cronTabs = ['jobs', 'runs', 'workflows'] as const
export type CronTab = (typeof cronTabs)[number]
/** A status the Jobs tab filters by: a run status, or `never_ran`. */
export type CronStatus = ListAllCronJobsStatusItem

const jobStatuses: CronStatus[] = Object.values(ListAllCronJobsStatusItem)
const runStatuses: CronStatus[] = Object.values(ListAllCronRunsStatusItem)

/** Narrows a Jobs status to one a run can have, as the Runs read requires. */
export function isRunStatus(status: CronStatus): status is ListAllCronRunsStatusItem {
  return runStatuses.includes(status)
}

/** The Cron page's address state: which tab, and what it is filtered to. */
export interface CronRouteState {
  tab: CronTab
  projectUIDs: string[]
  statuses: CronStatus[]
  /** Runs only: the one job whose runs are listed. */
  jobUID?: string
}

export function defaultCronRoute(): CronRouteState {
  return { tab: 'jobs', projectUIDs: [], statuses: [] }
}

/** Statuses a tab can filter by; only Jobs has runs that never happened. */
export function cronStatusesFor(tab: CronTab): CronStatus[] {
  return [...(tab === 'jobs' ? jobStatuses : runStatuses)]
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
  // The project dropdown holds one project, so only the first valid one applies
  // and the control always shows the filter the page is reading with.
  const project = query
    .getAll('cron_project')
    .map((value) => value.trim())
    .find(validUID)
  state.projectUIDs = project ? [project] : []
  const allowed = cronStatusesFor(state.tab)
  state.statuses =
    state.tab === 'workflows'
      ? []
      : unique(query.getAll('cron_status')).filter((s): s is CronStatus =>
          (allowed as string[]).includes(s),
        )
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
