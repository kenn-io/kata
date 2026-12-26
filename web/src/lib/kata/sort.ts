import { Setting, jsonCodec } from '@kenn-io/kit-ui'
import type { KataTaskSummary } from './types'
import { deadlineDate } from './view'

export type KataTaskSortKey = 'priority' | 'title' | 'updated' | 'owner' | 'id' | 'due'
export type KataTaskSortDirection = 'asc' | 'desc'

export interface KataTaskSort {
  key: KataTaskSortKey
  direction: KataTaskSortDirection
}

export const KATA_TASK_NATURAL_DIRECTION: Record<KataTaskSortKey, KataTaskSortDirection> = {
  priority: 'asc',
  title: 'asc',
  updated: 'desc',
  owner: 'asc',
  id: 'asc',
  due: 'asc',
}

export const DEFAULT_KATA_TASK_SORT: KataTaskSort = {
  key: 'updated',
  direction: KATA_TASK_NATURAL_DIRECTION.updated,
}

const SORT_STORAGE_KEY = 'kata:issue-sort/v1'

export function sortSetting(): Setting<KataTaskSort> {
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

export function toggleKataTaskSort(current: KataTaskSort, key: KataTaskSortKey): KataTaskSort {
  if (current.key === key) {
    return { key, direction: current.direction === 'asc' ? 'desc' : 'asc' }
  }
  return { key, direction: KATA_TASK_NATURAL_DIRECTION[key] }
}

const defaultCollator = new Intl.Collator()
const baseCollator = new Intl.Collator(undefined, { sensitivity: 'base' })
const numericCollator = new Intl.Collator(undefined, { numeric: true })

export function sortKataTasks(
  issues: readonly KataTaskSummary[],
  sort: KataTaskSort,
  childrenOf?: (issue: KataTaskSummary) => readonly KataTaskSummary[],
  dateOf: (issue: KataTaskSummary) => string | undefined = deadlineDate,
): KataTaskSummary[] {
  const dueDate = dueDateLookup(childrenOf, dateOf)
  const updatedAt = updatedTimestampLookup()
  return [...issues].sort((a, b) => compareWithDueDate(a, b, sort, dueDate, updatedAt))
}

function updatedTimestampLookup() {
  const timestamps = new Map<KataTaskSummary, number>()
  return (issue: KataTaskSummary): number => {
    const cached = timestamps.get(issue)
    if (cached !== undefined) return cached
    const parsed = Date.parse(issue.updated_at)
    const value = Number.isFinite(parsed) ? parsed : Number.NEGATIVE_INFINITY
    timestamps.set(issue, value)
    return value
  }
}

function dueDateLookup(
  childrenOf?: (issue: KataTaskSummary) => readonly KataTaskSummary[],
  dateOf: (issue: KataTaskSummary) => string | undefined = deadlineDate,
) {
  const dates = new Map<KataTaskSummary, string | undefined>()
  return (issue: KataTaskSummary): string | undefined => {
    if (dates.has(issue)) return dates.get(issue)
    const seen = new Set<string>()
    const visit = (item: KataTaskSummary): string | undefined => {
      if (seen.has(item.uid)) return undefined
      seen.add(item.uid)
      let earliest = dateOf(item)
      for (const child of childrenOf?.(item) ?? []) {
        const date = visit(child)
        if (date && (!earliest || date < earliest)) earliest = date
      }
      return earliest
    }
    const date = visit(issue)
    dates.set(issue, date)
    return date
  }
}

export function compareKataTasks(
  a: KataTaskSummary,
  b: KataTaskSummary,
  sort: KataTaskSort,
  childrenOf?: (issue: KataTaskSummary) => readonly KataTaskSummary[],
): number {
  return compareWithDueDate(a, b, sort, dueDateLookup(childrenOf), updatedTimestampLookup())
}

function compareWithDueDate(
  a: KataTaskSummary,
  b: KataTaskSummary,
  sort: KataTaskSort,
  dueDate: (issue: KataTaskSummary) => string | undefined,
  updatedAt: (issue: KataTaskSummary) => number,
): number {
  const missing = compareMissing(a, b, sort.key, dueDate)
  if (missing !== 0) return missing
  const primary =
    sort.key === 'due'
      ? defaultCollator.compare(dueDate(a) ?? '', dueDate(b) ?? '')
      : compareKey(a, b, sort.key, updatedAt)
  const ordered = sort.direction === 'asc' ? primary : -primary
  if (ordered !== 0) return ordered
  if (sort.key !== 'updated') {
    const updated = compareKey(a, b, 'updated', updatedAt)
    if (updated !== 0) return -updated
  }
  return defaultCollator.compare(a.uid, b.uid)
}

function compareMissing(
  a: KataTaskSummary,
  b: KataTaskSummary,
  key: KataTaskSortKey,
  dueDate: (issue: KataTaskSummary) => string | undefined,
): number {
  if (key === 'priority') {
    const am = a.priority === undefined
    const bm = b.priority === undefined
    if (am && bm) return 0
    if (am) return 1
    if (bm) return -1
  } else if (key === 'owner' || key === 'due') {
    const am = key === 'owner' ? !a.owner : !dueDate(a)
    const bm = key === 'owner' ? !b.owner : !dueDate(b)
    if (am && bm) return 0
    if (am) return 1
    if (bm) return -1
  }
  return 0
}

function compareKey(
  a: KataTaskSummary,
  b: KataTaskSummary,
  key: KataTaskSortKey,
  updatedAt: (issue: KataTaskSummary) => number,
): number {
  switch (key) {
    case 'priority':
      return (a.priority ?? 0) - (b.priority ?? 0)
    case 'title':
      return baseCollator.compare(a.title, b.title)
    case 'updated': {
      const av = updatedAt(a)
      const bv = updatedAt(b)
      if (av === bv) return 0
      return av < bv ? -1 : 1
    }
    case 'owner':
      return baseCollator.compare(a.owner ?? '', b.owner ?? '')
    case 'id':
      return numericCollator.compare(a.qualified_id, b.qualified_id)
    case 'due':
      return defaultCollator.compare(deadlineDate(a) ?? '', deadlineDate(b) ?? '')
  }
}
