import type { StatusDotStatus } from '@kenn-io/kit-ui'

import type { CronRun, TriggerResponse } from '../api/generated/models'

/**
 * What a run's status reads as: its label and dot. A running run the daemon
 * judges stale says so, as the terminal view does. Failed keeps the error
 * tone; skipped, cancelled and unknown carry no signal of their own, so their
 * dot stays quiet and the label names them.
 */
export function runStatus(run: Pick<CronRun, 'status' | 'staleness'>): {
  label: string
  dot: StatusDotStatus
} {
  switch (run.status) {
    case 'running':
      return run.staleness?.stale
        ? { label: 'running · stale', dot: 'stale' }
        : { label: 'running', dot: 'working' }
    case 'succeeded':
      return { label: run.status, dot: 'idle' }
    case 'failed':
      return { label: run.status, dot: 'unclean' }
    default:
      return { label: run.status, dot: 'quiet' }
  }
}

/** One line naming when a job fires. */
export function scheduleText(trigger: TriggerResponse): string {
  switch (trigger.kind) {
    case 'cron':
      return trigger.cron ?? 'Cron'
    case 'interval':
      return trigger.interval_seconds ? `Every ${trigger.interval_seconds}s` : 'Interval'
    case 'once':
      return trigger.at ? `Once at ${trigger.at}` : 'Once'
    case 'issue-scheduled':
      return 'Issue scheduled date'
    case 'issue-deadline':
      return 'Issue deadline'
    case 'manual':
      return 'Manual'
    default:
      return trigger.kind
  }
}
