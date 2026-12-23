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
  'FREQ=YEARLY;BYEASTER=0',
  'RRULE:FREQ=YEARLY;BYEASTER=-2,0,+1',
  ' RRULE:FREQ=YEARLY;BYEASTER=0\n',
  'FREQ=YEARLY;BYEASTER=-80',
  'FREQ=YEARLY;BYEASTER=257',
])('preserves %s in advanced mode', (raw) => {
  expect(parseRRule(raw)).toMatchObject({ kind: 'advanced', raw })
})

it.each(['', '0,', '1,x', '-81', '258'])('rejects invalid BYEASTER=%s', (value) => {
  expect(parseRRule(`FREQ=YEARLY;BYEASTER=${value}`).kind).toBe('invalid')
})
