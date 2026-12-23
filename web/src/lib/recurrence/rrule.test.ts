import { expect, it } from 'vitest'

import { formatRRule, parseRRule } from './rrule'

it.each([
  ['FREQ=MONTHLY;BYDAY=+1MO', 'Monthly on the 1st Monday'],
  ['FREQ=MONTHLY;BYMONTHDAY=+5', 'Monthly on day 5'],
  ['RRULE:FREQ=WEEKLY;BYDAY=MO', 'Weekly on Mon'],
])('formats %s as a common rule', (rule, summary) => {
  expect(formatRRule(rule)).toBe(summary)
})

it.each([
  [' RRULE:FREQ=YEARLY;BYEASTER=-2,0,+1\n', 'advanced'],
  ['FREQ=YEARLY;BYEASTER=-81;COUNT=1', 'advanced'],
  ['FREQ=YEARLY;BYEASTER=0,', 'invalid'],
  ['FREQ=YEARLY;BYEASTER=1,x', 'invalid'],
  ['FREQ=MONTHLY;BYDAY=+53MO', 'advanced'],
  ['FREQ=MONTHLY;BYDAY=+54MO', 'invalid'],
  ['FREQ=DAILY;BYSECOND=+59', 'advanced'],
  ['FREQ=DAILY;BYSECOND=+60', 'invalid'],
])('parses %s as %s and preserves the raw rule', (raw, kind) => {
  expect(parseRRule(raw)).toMatchObject({ kind, raw })
})
