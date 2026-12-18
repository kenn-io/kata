import type { StatusDotStatus } from '@kenn-io/kit-ui'

/** The dot a run status shows; skipped and unknown runs read as stale. */
export function statusDot(status: string): StatusDotStatus {
  switch (status) {
    case 'running':
      return 'working'
    case 'succeeded':
      return 'idle'
    case 'failed':
      return 'unclean'
    case 'cancelled':
      return 'quiet'
    default:
      return 'stale'
  }
}

interface Trigger {
  kind: string
  cron?: string
  interval_seconds?: number
  at?: string
}

/** One line naming when a job fires. */
export function scheduleText(trigger: Trigger): string {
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
