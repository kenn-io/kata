export function localDateString(date = new Date()): string {
  const year = date.getFullYear()
  const month = String(date.getMonth() + 1).padStart(2, '0')
  const day = String(date.getDate()).padStart(2, '0')
  return `${year}-${month}-${day}`
}

const MONTHS_SHORT = [
  'Jan',
  'Feb',
  'Mar',
  'Apr',
  'May',
  'Jun',
  'Jul',
  'Aug',
  'Sep',
  'Oct',
  'Nov',
  'Dec',
]

/**
 * Compact relative-time label suitable for a dense table column.
 * Mirrors the Linear/Things shorthand: "now", "5m", "3h", "2d" for
 * recent events; calendar month+day for older dates this year; month+
 * 2-digit year for prior years. Returns "-" if the input is empty or
 * unparseable so the column never collapses on missing data.
 */
/**
 * Compact absolute date label for table cells holding deadlines or
 * scheduled dates. Always uses calendar form ("May 1", "Dec 1 '24")
 * rather than relative units - useful when the absolute date is what
 * the user actually cares about. Returns "" for empty input.
 */
export function shortDate(iso: string | undefined, now = new Date()): string {
  if (!iso) return ''
  const head = iso.slice(0, 10)
  // Strict YYYY-MM-DD with sane month/day ranges so malformed metadata
  // like "2026-13-01" renders the raw string instead of "undefined 1".
  if (!/^\d{4}-\d{2}-\d{2}$/.test(head)) return iso
  const [year, month, day] = head.split('-').map((p) => Number(p)) as [number, number, number]
  if (!year || month < 1 || month > 12 || day < 1 || day > 31) return iso
  const monthDay = `${MONTHS_SHORT[month - 1]} ${day}`
  if (year === now.getFullYear()) return monthDay
  return `${monthDay} '${String(year).slice(-2)}`
}

export function relativeTime(iso: string | undefined, now = new Date()): string {
  if (!iso) return '-'
  const ts = Date.parse(iso)
  if (Number.isNaN(ts)) return '-'
  const then = new Date(ts)
  const seconds = Math.round((now.getTime() - ts) / 1000)
  if (seconds < 45) return 'now'
  const minutes = Math.round(seconds / 60)
  if (minutes < 60) return `${minutes}m`
  const hours = Math.round(minutes / 60)
  if (hours < 24) return `${hours}h`
  const days = Math.round(hours / 24)
  if (days < 7) return `${days}d`
  const monthDay = `${MONTHS_SHORT[then.getMonth()]} ${then.getDate()}`
  if (then.getFullYear() === now.getFullYear()) return monthDay
  return `${monthDay} '${String(then.getFullYear()).slice(-2)}`
}

export function validISODate(input: string): boolean {
  const match = /^(\d{4})-(\d{2})-(\d{2})$/.exec(input)
  if (!match) return false
  const year = Number(match[1])
  const month = Number(match[2])
  const day = Number(match[3])
  const date = new Date(Date.UTC(year, month - 1, day))
  return (
    date.getUTCFullYear() === year && date.getUTCMonth() === month - 1 && date.getUTCDate() === day
  )
}

const planningValue =
  /^(\d{4}-\d{2}-\d{2})(?:T(?:[01]\d|2[0-3]):[0-5]\d(:[0-5]\d(?:\.\d+)?)?(Z)?)?(?:\[(.+)\])?$/

/**
 * The day of a saved planning value, or undefined when the server would not
 * read the value: a day, a time without an offset, or a UTC time, with an
 * optional zone such as [Europe/Berlin] on the first two.
 */
export function readableDay(saved: unknown): string | undefined {
  const match = typeof saved === 'string' ? planningValue.exec(saved) : null
  if (!match) return undefined
  const [, day = '', seconds, utc, zone] = match
  if (!validISODate(day) || (utc && (!seconds || zone))) return undefined
  if (zone) {
    try {
      new Intl.DateTimeFormat('en-US', { timeZone: zone })
    } catch {
      return undefined
    }
  }
  return day
}

export function formatDay(value: string): string {
  const dateOnly = /^\d{4}-\d{2}-\d{2}$/.test(value)
  if (dateOnly && !validISODate(value)) return value
  const date = dateOnly ? new Date(`${value}T00:00:00`) : new Date(value)
  if (Number.isNaN(date.getTime())) return value
  return date.toLocaleDateString(undefined, {
    month: 'short',
    day: 'numeric',
    year: date.getFullYear() === new Date().getFullYear() ? undefined : 'numeric',
  })
}

// planningLabel names the shown day of a saved value and, when it has one, its
// time. A value saved on another day than the one shown names that day too. A
// value with no zone of its own is read in the task's zone, when it has one.
export function planningLabel(saved: unknown, day: string, taskZone?: unknown): string {
  const match =
    typeof saved === 'string' ? /^(.{10})T([\d:.,]+?)(Z?)(?:\[(.+)\])?$/.exec(saved) : null
  if (!match) return formatDay(day)
  const ownZone = typeof taskZone === 'string' ? taskZone : ''
  const [, savedDay = '', clock = '', utc, zone = utc ? 'UTC' : ownZone] = match
  const time = `${clock.replace(/^(\d\d:\d\d):00$/, '$1')}${zone ? ` ${zone}` : ''}`
  if (savedDay === day) return `${formatDay(day)}, ${time}`
  return `${formatDay(day)} (${formatDay(savedDay)}, ${time})`
}

// ISO dates parse at UTC midnight, so the difference counts whole calendar days.
export function redate(saved: unknown, shown: string, picked: string): string {
  if (typeof saved !== 'string') return picked
  const savedDay = saved.slice(0, 10)
  if (!validISODate(savedDay) || !validISODate(shown) || !validISODate(picked)) return picked
  const shift = Date.parse(picked) - Date.parse(shown)
  return new Date(Date.parse(savedDay) + shift).toISOString().slice(0, 10) + saved.slice(10)
}
