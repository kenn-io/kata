import { cleanup, fireEvent, render, screen } from '@testing-library/svelte'
import { afterEach, describe, expect, test, vi } from 'vitest'
import RecurrenceEditor from './RecurrenceEditor.svelte'
import RecurrenceEditorDialog from './RecurrenceEditorDialog.svelte'
import RecurrenceDeleteDialog from './RecurrenceDeleteDialog.svelte'
import { ADVANCED_LAST_WEEKDAY } from '../lib/recurrence/__fixtures__/advancedRules'
import { MONTH_LONG } from '../lib/recurrence/rrule'
import type {
  KataCreateRecurrenceInput,
  KataPatchRecurrenceInput,
  KataRecurrence,
} from '../lib/kata/types'

type CreateRecurrence = (projectID: number, input: KataCreateRecurrenceInput) => Promise<void>
type PatchRecurrence = (
  recurrence: KataRecurrence,
  input: KataPatchRecurrenceInput,
  etag: string,
) => Promise<void>

afterEach(cleanup)

const createMode = { kind: 'create', projectID: 1, initialIssueRef: 'abc4' } as const

const sample: KataRecurrence = {
  id: 7,
  uid: 'rec-uid',
  project_id: 1,
  rrule: 'FREQ=WEEKLY;INTERVAL=1;BYDAY=MO',
  dtstart: '2026-05-20',
  timezone: 'America/Chicago',
  template_title: 'Weekly review',
  template_body: 'Body',
  template_owner: 'user-a',
  template_priority: 2,
  template_labels: ['routine'],
  template_metadata: { k: 'v' },
  next_occurrence_key: '2026-05-27',
  last_materialized_uid: undefined,
  author: 'user-a',
  revision: 1,
  created_at: '2026-05-15T12:00:00.000Z',
  updated_at: '2026-05-15T12:00:00.000Z',
}
const editMode = { kind: 'edit' as const, recurrence: sample, etag: '"rev-1"' }

async function chooseDropdown(title: string, option: string): Promise<void> {
  await fireEvent.click(screen.getByRole('combobox', { name: new RegExp(`^${title}:`) }))
  await fireEvent.click(screen.getByRole('option', { name: option }))
}

async function pickStartDate(label: string, nextMonths = 0): Promise<void> {
  await fireEvent.click(screen.getByRole('button', { name: /^Start date:/ }))
  for (let i = 0; i < nextMonths; i += 1) {
    await fireEvent.click(screen.getByRole('button', { name: 'Next month' }))
  }
  await fireEvent.click(screen.getByRole('gridcell', { name: new RegExp(label) }))
}

function expectDropdown(title: string, value: string): void {
  expect(screen.getByRole('combobox', { name: `${title}: ${value}` })).toBeTruthy()
}

describe('RecurrenceEditor — Common-mode rendering', () => {
  test('opens for a task whose saved checklist is not a list', () => {
    const checklist = 'junk' as unknown as []
    render(RecurrenceEditor, {
      props: {
        mode: { ...createMode, prefill: { title: 'Weekly review', checklist } },
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    expect(screen.getByDisplayValue('Weekly review')).toBeTruthy()
  })

  test('create mode renders frequency, interval, end, dtstart, timezone', () => {
    render(RecurrenceEditor, {
      props: {
        mode: createMode,
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    expect(screen.getByLabelText(/Frequency/i)).toBeTruthy()
    expect(screen.getByLabelText(/Every/i)).toBeTruthy()
    expect(screen.getByLabelText(/Start date/i)).toBeTruthy()
    expect(screen.getByLabelText(/Timezone/i)).toBeTruthy()
    expect(screen.getByText(/Never/i)).toBeTruthy()
  })

  test('default frequency is Weekly with INTERVAL=1 and one weekday selected', () => {
    render(RecurrenceEditor, {
      props: {
        mode: createMode,
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    expectDropdown('Frequency', 'week')
    const interval = screen.getByLabelText<HTMLInputElement>(/Every/i)
    expect(interval.value).toBe('1')
    // Exactly one weekday chip is pre-selected (matches dtstart's weekday)
    const pressed = screen
      .getAllByRole('button', { pressed: true })
      .filter((b) => /^(Mon|Tue|Wed|Thu|Fri|Sat|Sun)$/.test(b.textContent ?? ''))
    expect(pressed).toHaveLength(1)
  })

  test('switching to Monthly shows day-of-month and nth-weekday radio', async () => {
    render(RecurrenceEditor, {
      props: {
        mode: createMode,
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    await chooseDropdown('Frequency', 'month')
    expect(screen.getByLabelText(/On day/i)).toBeTruthy()
    expect(screen.getByLabelText(/On the/i)).toBeTruthy()
  })

  test('switching to Yearly shows month select and optional day-in-month controls', async () => {
    render(RecurrenceEditor, {
      props: {
        mode: createMode,
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    await chooseDropdown('Frequency', 'year')
    expectDropdown('Month', MONTH_LONG[new Date().getMonth()]!)
  })

  test('Monthly last-day → Yearly On-day: yearly day input is enabled (no leaked Monthly state)', async () => {
    // Regression: the Monthly "Last day of month" checkbox
    // shares the dayInMonthLastDay flag with the Yearly day field, and
    // historically the Yearly day input was wired with
    // disabled={... || dayInMonthLastDay}, so switching freq from
    // Monthly→Yearly left it disabled. The fix in buildCommonRuleFromForm
    // is to ignore dayInMonthLastDay for the Yearly path; this test
    // pins the editor behavior end-to-end via the rendered inputs.
    render(RecurrenceEditor, {
      props: {
        mode: createMode,
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    await chooseDropdown('Frequency', 'month')
    const lastDay = screen.getByLabelText<HTMLInputElement>(/Last day of month/i)
    await fireEvent.click(lastDay)
    expect(lastDay.checked).toBe(true)
    await chooseDropdown('Frequency', 'year')
    // Click the "On day" radio for yearly mode so the day input becomes
    // the user-active control (the editor leaves yearlyDayMode at
    // "none" by default).
    const onDayRadios = screen.getAllByLabelText(/On day/i)
    const yearlyOnDay = onDayRadios.find(
      (el) => (el as HTMLInputElement).getAttribute('name') === 'yearlyDayMode',
    ) as HTMLInputElement | undefined
    expect(yearlyOnDay).toBeTruthy()
    await fireEvent.click(yearlyOnDay!)
    // The day field in the yearly "On day" row should be enabled, not
    // blocked by the leaked Monthly lastDay flag. NumberInput publishes
    // its limit as aria-valuemax.
    const dayInputs = screen.getAllByRole<HTMLInputElement>('spinbutton')
    const yearlyDayInput = dayInputs.find(
      (el) => el.getAttribute('aria-valuemax') === '31' && !el.disabled,
    )
    expect(yearlyDayInput).toBeTruthy()
  })

  test('End=After N reveals a numeric input', async () => {
    render(RecurrenceEditor, {
      props: {
        mode: createMode,
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    await fireEvent.click(screen.getByLabelText(/After/i))
    expect(screen.getByLabelText(/occurrences/i)).toBeTruthy()
  })
})

describe('RecurrenceEditorDialog — closing', () => {
  function open(onCreate: CreateRecurrence = vi.fn()) {
    const onClose = vi.fn()
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: createMode,
        actor: 'user-a',
        onClose,
        onCreate,
        onPatch: vi.fn(),
      },
    })
    return onClose
  }
  const title = () => screen.getByLabelText<HTMLInputElement>('Title')
  async function press(name: string) {
    const button = screen.getByRole('button', { name })
    button.focus()
    await fireEvent.click(button)
  }
  const escape = () => fireEvent.keyDown(document.activeElement!, { key: 'Escape' })

  test.each(['Escape', 'Cancel'])('closes an untouched form at once on %s', async (how) => {
    const onClose = open()
    await (how === 'Escape' ? escape() : press('Cancel'))
    expect(onClose).toHaveBeenCalledOnce()
  })

  test.each(['Escape', 'Cancel'])('asks before %s discards edits', async (how) => {
    const onClose = open()
    title().focus()
    await fireEvent.input(title(), { target: { value: 'Weekly review' } })
    await (how === 'Escape' ? escape() : press('Cancel'))
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Keep editing' }))

    await escape()
    expect(screen.queryByRole('button', { name: 'Discard' })).toBeNull()
    expect(title().value).toBe('Weekly review')
    await vi.waitFor(() =>
      expect(document.activeElement).toBe(
        how === 'Escape' ? title() : screen.getByRole('button', { name: 'Cancel' }),
      ),
    )
    expect(onClose).not.toHaveBeenCalled()

    await escape()
    await press('Discard')
    expect(onClose).toHaveBeenCalledOnce()
  })

  test('ignores Escape while saving', async () => {
    const save = Promise.withResolvers<void>()
    const onClose = open(() => save.promise)
    await fireEvent.input(title(), { target: { value: 'Weekly review' } })
    await press('Save')
    await fireEvent.keyDown(document.body, { key: 'Escape' })
    expect(screen.queryByRole('button', { name: 'Discard' })).toBeNull()
    expect(onClose).not.toHaveBeenCalled()
  })
})

describe('RecurrenceEditor — delete', () => {
  test('confirms recoverable recurrence deletion and respects authority fencing', async () => {
    const onConfirm = vi.fn()
    const view = render(RecurrenceDeleteDialog, {
      props: {
        open: true,
        recurrence: sample,
        onConfirm,
        onCancel: vi.fn(),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Stop repeating' }))
    expect(onConfirm).toHaveBeenCalledOnce()

    await view.rerender({ disabled: true })
    const deleteButton = screen.getByRole<HTMLButtonElement>('button', { name: 'Stop repeating' })
    expect(deleteButton.disabled).toBe(true)
  })
})

describe('RecurrenceEditor — Template block + summary', () => {
  test('renders title (required), body, owner, priority, labels, metadata', () => {
    render(RecurrenceEditor, {
      props: {
        mode: createMode,
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    expect(screen.getByLabelText(/Title/i)).toBeTruthy()
    expect(screen.getByLabelText<HTMLInputElement>(/Title/i).required).toBe(true)
    expect(screen.getByLabelText(/Body/i)).toBeTruthy()
    expect(screen.getByLabelText(/Owner/i)).toBeTruthy()
    expect(screen.getByLabelText(/Priority/i)).toBeTruthy()
    expect(screen.getByLabelText(/Labels/i)).toBeTruthy()
    expect(screen.getByLabelText(/Metadata/i)).toBeTruthy()
  })

  test('compact summary updates as the form changes', async () => {
    render(RecurrenceEditor, {
      props: {
        mode: createMode,
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    const summary = screen.getByTestId('recurrence-summary')
    expect(summary.textContent ?? '').toMatch(/^Weekly on /)
    await chooseDropdown('Frequency', 'day')
    expect(summary.textContent).toBe('Daily')
  })

  test('compact summary reflects Advanced-mode RRULE', async () => {
    render(RecurrenceEditor, {
      props: {
        mode: createMode,
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    await fireEvent.click(screen.getByRole('button', { name: /Advanced/i }))
    const textarea = screen.getByLabelText<HTMLTextAreaElement>(/RRULE/i)
    await fireEvent.input(textarea, { target: { value: 'FREQ=DAILY;INTERVAL=2' } })
    const summary = screen.getByTestId('recurrence-summary')
    expect(summary.textContent).toBe('Every 2 days')
  })

  test('compact summary is hidden when Advanced-mode RRULE is invalid', async () => {
    render(RecurrenceEditor, {
      props: {
        mode: createMode,
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    await fireEvent.click(screen.getByRole('button', { name: /Advanced/i }))
    const textarea = screen.getByLabelText<HTMLTextAreaElement>(/RRULE/i)
    await fireEvent.input(textarea, { target: { value: 'FREQ=FORTNIGHTLY' } })
    // The empty styled block was rendering as a visible blank stripe
    // above the parser error; the editor should drop the element when
    // there's nothing to show.
    expect(screen.queryByTestId('recurrence-summary')).toBeNull()
  })
})

describe('RecurrenceEditor — mode toggle', () => {
  test('toggle to Advanced fills textarea with canonical serialization of current form', async () => {
    render(RecurrenceEditor, {
      props: {
        mode: createMode,
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    await fireEvent.click(screen.getByRole('button', { name: /Advanced/i }))
    const textarea = screen.getByLabelText<HTMLTextAreaElement>(/RRULE/i)
    expect(textarea.value).toMatch(/^FREQ=WEEKLY;INTERVAL=1;BYDAY=/)
  })

  test('Advanced → Common: common rule switches modes and populates the form', async () => {
    render(RecurrenceEditor, {
      props: {
        mode: createMode,
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    await fireEvent.click(screen.getByRole('button', { name: /Advanced/i }))
    const textarea = screen.getByLabelText<HTMLTextAreaElement>(/RRULE/i)
    await fireEvent.input(textarea, { target: { value: 'FREQ=DAILY;INTERVAL=2' } })
    await fireEvent.click(screen.getByRole('button', { name: /Use Common mode/i }))
    expectDropdown('Frequency', 'day')
    expect(screen.getByLabelText<HTMLInputElement>(/Every/i).value).toBe('2')
  })

  test('Advanced → Common: advanced-only rule stays in Advanced with reason text', async () => {
    render(RecurrenceEditor, {
      props: {
        mode: createMode,
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    await fireEvent.click(screen.getByRole('button', { name: /Advanced/i }))
    const textarea = screen.getByLabelText<HTMLTextAreaElement>(/RRULE/i)
    await fireEvent.input(textarea, { target: { value: ADVANCED_LAST_WEEKDAY } })
    expect(screen.queryByRole('button', { name: /Use Common mode/i })).toBeNull()
    expect(screen.getByTestId('rrule-feedback').textContent ?? '').toMatch(/Advanced/)
  })

  test('invalid RRULE in Advanced disables Save and shows parse error', async () => {
    render(RecurrenceEditor, {
      props: {
        mode: createMode,
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    await fireEvent.click(screen.getByRole('button', { name: /Advanced/i }))
    const textarea = screen.getByLabelText<HTMLTextAreaElement>(/RRULE/i)
    await fireEvent.input(textarea, { target: { value: 'FREQ=FORTNIGHTLY' } })
    expect(screen.getByTestId('rrule-feedback').textContent ?? '').toMatch(/unknown FREQ value/i)
    expect(textarea.getAttribute('aria-invalid')).toBe('true')
  })
})

describe('RecurrenceEditor — create mode follows the start date', () => {
  afterEach(() => vi.useRealTimers())

  function renderCreate(initialStartDate?: string) {
    // Wednesday
    vi.useFakeTimers({ toFake: ['Date'], now: new Date(2026, 11, 23, 12) })
    const onCreate = vi.fn<CreateRecurrence>().mockResolvedValue(undefined)
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: { ...createMode, initialStartDate },
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate,
        onPatch: vi.fn(),
      },
    })
    return onCreate
  }

  async function save(onCreate: ReturnType<typeof renderCreate>): Promise<string> {
    await fireEvent.input(screen.getByLabelText(/Title/i), { target: { value: 'x' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    return onCreate.mock.calls[0]![1].rrule
  }

  test.each([
    ['2030-03-15', '2030-03-15', 3],
    [undefined, '2026-12-23', 12],
    ['legacy-invalid', '2026-12-23', 12],
  ])(
    'yearly repeat starts on the scheduled date or today (%s)',
    async (scheduled, start, month) => {
      const onCreate = renderCreate(scheduled)
      await chooseDropdown('Frequency', 'year')
      expect(await save(onCreate)).toBe(`FREQ=YEARLY;INTERVAL=1;BYMONTH=${month}`)
      expect(onCreate.mock.calls[0]![1].dtstart).toBe(start)
    },
  )

  // Monday
  const pickMonday = () => pickStartDate('January 18, 2027', 1)

  test.each([
    ['week', 'FREQ=WEEKLY;INTERVAL=1;BYDAY=MO'],
    ['month', 'FREQ=MONTHLY;INTERVAL=1;BYMONTHDAY=18'],
    ['year', 'FREQ=YEARLY;INTERVAL=1;BYMONTH=1'],
  ])('%s rule takes its day from the picked date', async (frequency, rrule) => {
    const onCreate = renderCreate()
    await chooseDropdown('Frequency', frequency)
    await pickMonday()
    expect(await save(onCreate)).toBe(rrule)
  })

  test('nth-weekday takes its ordinal and weekday from the picked date', async () => {
    const onCreate = renderCreate()
    await chooseDropdown('Frequency', 'month')
    await fireEvent.click(screen.getByLabelText(/On the/i))
    await pickMonday()
    expect(await save(onCreate)).toBe('FREQ=MONTHLY;INTERVAL=1;BYDAY=3MO')
  })

  test.each([29, 30, 31])('a start date on day %i takes the last weekday', async (day) => {
    const onCreate = renderCreate()
    await chooseDropdown('Frequency', 'month')
    await fireEvent.click(screen.getByLabelText(/On the/i))
    await pickStartDate(`January ${day}, 2027`, 1)
    expectDropdown('Monthly ordinal', 'Last')
    expect(await save(onCreate)).toMatch(/BYDAY=-1(FR|SA|SU)$/)
  })

  test('keeps weekdays the user chose', async () => {
    const onCreate = renderCreate()
    await fireEvent.click(screen.getByRole('button', { name: 'Fri' }))
    await pickMonday()
    expect(await save(onCreate)).toBe('FREQ=WEEKLY;INTERVAL=1;BYDAY=WE,FR')
  })

  test('keeps a day of month the user chose', async () => {
    const onCreate = renderCreate()
    await chooseDropdown('Frequency', 'month')
    await fireEvent.input(screen.getByLabelText('Day of month'), { target: { value: '5' } })
    await pickMonday()
    expect(await save(onCreate)).toBe('FREQ=MONTHLY;INTERVAL=1;BYMONTHDAY=5')
  })

  test('keeps a month the user chose', async () => {
    const onCreate = renderCreate()
    await chooseDropdown('Frequency', 'year')
    await chooseDropdown('Month', 'March')
    await pickMonday()
    expect(await save(onCreate)).toBe('FREQ=YEARLY;INTERVAL=1;BYMONTH=3')
  })

  test('keeps an ordinal the user chose', async () => {
    const onCreate = renderCreate()
    await chooseDropdown('Frequency', 'month')
    await fireEvent.click(screen.getByLabelText(/On the/i))
    await chooseDropdown('Monthly ordinal', '2nd')
    await pickMonday()
    expect(await save(onCreate)).toBe('FREQ=MONTHLY;INTERVAL=1;BYDAY=2MO')
  })

  test('rule text left untouched in Advanced follows the picked date', async () => {
    const onCreate = renderCreate()
    await fireEvent.click(screen.getByRole('button', { name: /Advanced/i }))
    await pickMonday()
    expect(screen.getByLabelText<HTMLTextAreaElement>(/RRULE/i).value).toBe(
      'FREQ=WEEKLY;INTERVAL=1;BYDAY=MO',
    )
    expect(await save(onCreate)).toBe('FREQ=WEEKLY;INTERVAL=1;BYDAY=MO')
  })

  test('rule text the user typed stays when the date changes', async () => {
    const onCreate = renderCreate()
    await fireEvent.click(screen.getByRole('button', { name: /Advanced/i }))
    await fireEvent.input(screen.getByLabelText(/RRULE/i), {
      target: { value: 'FREQ=DAILY;INTERVAL=2' },
    })
    await pickMonday()
    expect(await save(onCreate)).toBe('FREQ=DAILY;INTERVAL=2')
  })

  async function useTypedRule(rrule: string): Promise<void> {
    await fireEvent.click(screen.getByRole('button', { name: /Advanced/i }))
    await fireEvent.input(screen.getByLabelText(/RRULE/i), { target: { value: rrule } })
    await fireEvent.click(screen.getByRole('button', { name: /Use Common mode/i }))
  }

  test.each([
    ['FREQ=WEEKLY;INTERVAL=2', 'FREQ=WEEKLY;INTERVAL=2;BYDAY=MO'],
    ['FREQ=MONTHLY;INTERVAL=2', 'FREQ=MONTHLY;INTERVAL=2;BYMONTHDAY=18'],
    ['FREQ=YEARLY;INTERVAL=2', 'FREQ=YEARLY;INTERVAL=2;BYMONTH=1'],
  ])('%s leaves the day it omits to the picked date', async (typed, rrule) => {
    const onCreate = renderCreate()
    await useTypedRule(typed)
    await pickMonday()
    expect(await save(onCreate)).toBe(rrule)
  })

  test('a typed monthly rule leaves the nth weekday to the picked date', async () => {
    const onCreate = renderCreate()
    await useTypedRule('FREQ=MONTHLY;INTERVAL=2')
    await fireEvent.click(screen.getByLabelText(/On the/i))
    await pickMonday()
    expect(await save(onCreate)).toBe('FREQ=MONTHLY;INTERVAL=2;BYDAY=3MO')
  })

  test('still follows the date after an untouched visit to Advanced', async () => {
    const onCreate = renderCreate()
    await fireEvent.click(screen.getByRole('button', { name: /Advanced/i }))
    await fireEvent.click(screen.getByRole('button', { name: /Use Common mode/i }))
    await pickMonday()
    expect(await save(onCreate)).toBe('FREQ=WEEKLY;INTERVAL=1;BYDAY=MO')
  })
})

describe('RecurrenceEditor (via dialog) — submit create', () => {
  test('happy path: builds {actor, rrule, dtstart, timezone, template} and calls onCreate; onClose fires on success', async () => {
    const onCreate = vi.fn<CreateRecurrence>().mockResolvedValue(undefined)
    const onClose = vi.fn()
    render(RecurrenceEditorDialog, {
      props: { open: true, mode: createMode, actor: 'user-a', onClose, onCreate, onPatch: vi.fn() },
    })
    await fireEvent.input(screen.getByLabelText(/Title/i), { target: { value: 'Weekly review' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(onCreate).toHaveBeenCalledTimes(1)
    const [projectID, payload] = onCreate.mock.calls[0]!
    expect(projectID).toBe(1)
    expect(payload.initialIssueRef).toBe('abc4')
    expect(payload.actor).toBe('user-a')
    expect(payload.rrule).toMatch(/^FREQ=WEEKLY;INTERVAL=1;BYDAY=/)
    expect(payload.template.title).toBe('Weekly review')
    expect(payload.timezone).toBeUndefined()
    expect(payload.fallbackTimezone).toBe(Intl.DateTimeFormat().resolvedOptions().timeZone)
    expect(onClose).toHaveBeenCalledTimes(1)
  })

  test('400 validation error: dialog stays open, inline message shown, onClose not called', async () => {
    const apiError = Object.assign(new Error('template_title is required'), {
      status: 400,
      code: 'validation',
    })
    const onCreate = vi.fn<CreateRecurrence>().mockRejectedValue(apiError)
    const onClose = vi.fn()
    render(RecurrenceEditorDialog, {
      props: { open: true, mode: createMode, actor: 'user-a', onClose, onCreate, onPatch: vi.fn() },
    })
    await fireEvent.input(screen.getByLabelText(/Title/i), { target: { value: 'X' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(onClose).not.toHaveBeenCalled()
    expect(screen.getByText('template_title is required')).toBeTruthy()
  })

  test('metadata that is not a JSON object is refused before onCreate', async () => {
    const onCreate = vi.fn<CreateRecurrence>()
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: createMode,
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate,
        onPatch: vi.fn(),
      },
    })
    await fireEvent.input(screen.getByLabelText(/Title/i), { target: { value: 'X' } })
    await fireEvent.input(screen.getByLabelText(/Metadata/i), { target: { value: '["a"]' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(onCreate).not.toHaveBeenCalled()
    expect(screen.getByRole('alert').textContent).toBe('Metadata must be a JSON object')
  })

  test('invalid Advanced RRULE: Save is disabled and onCreate is never called', async () => {
    const onCreate = vi.fn<CreateRecurrence>()
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: createMode,
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate,
        onPatch: vi.fn(),
      },
    })
    await fireEvent.click(screen.getByRole('button', { name: /Advanced/i }))
    const textarea = screen.getByLabelText<HTMLTextAreaElement>(/RRULE/i)
    await fireEvent.input(textarea, { target: { value: 'FREQ=FORTNIGHTLY' } })
    const save = screen.getByRole<HTMLButtonElement>('button', { name: 'Save' })
    expect(save.disabled).toBe(true)
    await fireEvent.click(save)
    expect(onCreate).not.toHaveBeenCalled()
  })

  test('authority fencing disables Save without closing or discarding the recurrence draft', async () => {
    const onCreate = vi.fn<CreateRecurrence>().mockResolvedValue(undefined)
    const onClose = vi.fn()
    const view = render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: createMode,
        actor: 'user-a',
        onClose,
        onCreate,
        onPatch: vi.fn(),
      },
    })
    await fireEvent.input(screen.getByLabelText(/Title/i), {
      target: { value: 'Preserve this draft' },
    })
    await view.rerender({ disabled: true })

    const save = screen.getByRole<HTMLButtonElement>('button', { name: 'Save' })
    expect(save.disabled).toBe(true)
    await fireEvent.click(save)

    expect(onCreate).not.toHaveBeenCalled()
    expect(onClose).not.toHaveBeenCalled()
    expect(screen.getByLabelText<HTMLInputElement>(/Title/i).value).toBe('Preserve this draft')

    await view.rerender({ disabled: false })
    expect(save.disabled).toBe(false)
    await fireEvent.click(save)
    expect(onCreate).toHaveBeenCalledOnce()
    expect(onClose).toHaveBeenCalledOnce()
  })

  test('WEEKLY with no weekdays selected: Save is disabled', async () => {
    const onCreate = vi.fn<CreateRecurrence>()
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: createMode,
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate,
        onPatch: vi.fn(),
      },
    })
    await fireEvent.input(screen.getByLabelText(/Title/i), { target: { value: 'x' } })
    const pressed = screen
      .getAllByRole('button', { pressed: true })
      .filter((b) => /^(Mon|Tue|Wed|Thu|Fri|Sat|Sun)$/.test(b.textContent ?? ''))
    expect(pressed).toHaveLength(1)
    await fireEvent.click(pressed[0]!)
    const save = screen.getByRole<HTMLButtonElement>('button', { name: 'Save' })
    expect(save.disabled).toBe(true)
    await fireEvent.click(save)
    expect(onCreate).not.toHaveBeenCalled()
  })

  test('invalid Common-mode numeric values disable Save', async () => {
    const onCreate = vi.fn<CreateRecurrence>()
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: createMode,
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate,
        onPatch: vi.fn(),
      },
    })
    await fireEvent.input(screen.getByLabelText(/Title/i), { target: { value: 'x' } })
    await fireEvent.input(screen.getByLabelText(/Every/i), { target: { value: '0' } })
    const save = screen.getByRole<HTMLButtonElement>('button', { name: 'Save' })
    expect(save.disabled).toBe(true)
    await fireEvent.click(save)
    expect(onCreate).not.toHaveBeenCalled()
  })
})

describe('RecurrenceEditor — edit mode prefill', () => {
  test('Common rule loads into Common mode with form prefilled', () => {
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: editMode,
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate: vi.fn(),
        onPatch: vi.fn(),
      },
    })
    expectDropdown('Frequency', 'week')
    expect(screen.getByLabelText<HTMLInputElement>(/Title/i).value).toBe('Weekly review')
  })

  test('Advanced rule opens in Advanced mode', () => {
    const advEdit = {
      kind: 'edit' as const,
      recurrence: { ...sample, rrule: ADVANCED_LAST_WEEKDAY },
      etag: '"rev-1"',
    }
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: advEdit,
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate: vi.fn(),
        onPatch: vi.fn(),
      },
    })
    expect(screen.getByLabelText<HTMLTextAreaElement>(/RRULE/i).value).toBe(ADVANCED_LAST_WEEKDAY)
  })
})

describe('RecurrenceEditor — edit diff', () => {
  test('a saved series with no weekday gets the start date weekday back from Advanced', async () => {
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: editMode,
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate: vi.fn(),
        onPatch: vi.fn(),
      },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Mon' }))
    await fireEvent.click(screen.getByRole('button', { name: /Advanced/i }))
    await fireEvent.click(screen.getByRole('button', { name: /Use Common mode/i }))
    expect(screen.getByRole('button', { name: 'Wed', pressed: true })).toBeTruthy()
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Save' }).disabled).toBe(false)
  })

  test('nth-weekday on a saved day-of-month series starts at 1st', async () => {
    render(RecurrenceEditor, {
      props: {
        mode: {
          kind: 'edit',
          recurrence: { ...sample, rrule: 'FREQ=MONTHLY;INTERVAL=1;BYMONTHDAY=20' },
          etag: '"rev-1"',
        },
        actor: 'user-a',
        onCreate: vi.fn(),
        onPatch: vi.fn(),
        onSaved: vi.fn(),
      },
    })
    await fireEvent.click(screen.getByLabelText(/On the/i))
    expectDropdown('Monthly ordinal', '1st')
  })

  test('unchanged form: Save is disabled, onPatch is never called', async () => {
    const onPatch = vi.fn<PatchRecurrence>()
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: editMode,
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate: vi.fn(),
        onPatch,
      },
    })
    const save = screen.getByRole<HTMLButtonElement>('button', { name: 'Save' })
    expect(save.disabled).toBe(true)
    await fireEvent.click(save)
    expect(onPatch).not.toHaveBeenCalled()
  })

  test('template title changed: patch contains only template.title', async () => {
    const onPatch = vi.fn<PatchRecurrence>().mockResolvedValue(undefined)
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: {
          kind: 'edit',
          recurrence: { ...sample, timezone: 'Asia/Kolkata' },
          etag: '"rev-1"',
        },
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate: vi.fn(),
        onPatch,
      },
    })
    expectDropdown('Timezone', 'Asia/Kolkata')
    await fireEvent.input(screen.getByLabelText(/Title/i), { target: { value: 'New title' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    const [, payload, etag] = onPatch.mock.calls[0]!
    expect(payload).toEqual({ actor: 'user-a', template: { title: 'New title' } })
    expect(etag).toBe('"rev-1"')
  })

  test('choosing System default asks the daemon for its default zone', async () => {
    const onPatch = vi.fn<PatchRecurrence>().mockResolvedValue(undefined)
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: editMode,
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate: vi.fn(),
        onPatch,
      },
    })
    await chooseDropdown('Timezone', 'System default')
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    const [, payload] = onPatch.mock.calls[0]!
    expect(payload).toEqual({
      actor: 'user-a',
      fallbackTimezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
    })
  })

  test('schedule-only edit preserves template body whitespace', async () => {
    const onPatch = vi.fn<PatchRecurrence>().mockResolvedValue(undefined)
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: {
          kind: 'edit',
          recurrence: { ...sample, template_body: '  Body\n' },
          etag: '"rev-1"',
        },
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate: vi.fn(),
        onPatch,
      },
    })

    await pickStartDate('May 18, 2026')
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))

    const [, payload] = onPatch.mock.calls[0]!
    expect(payload).not.toHaveProperty('template')
  })

  test('clearing owner and priority sends explicit clear operations', async () => {
    const onPatch = vi.fn<PatchRecurrence>().mockResolvedValue(undefined)
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: editMode,
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate: vi.fn(),
        onPatch,
      },
    })
    await fireEvent.input(screen.getByLabelText(/Owner/i), { target: { value: '' } })
    await chooseDropdown('Priority', '(none)')
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))

    const [, payload] = onPatch.mock.calls[0]!
    expect(payload).toEqual({
      actor: 'user-a',
      template: { clearOwner: true, clearPriority: true },
    })
  })

  test('common mode canonicalizes but unchanged semantic rule does not patch rrule', async () => {
    const onPatch = vi.fn<PatchRecurrence>().mockResolvedValue(undefined)
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: editMode,
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate: vi.fn(),
        onPatch,
      },
    })
    await fireEvent.input(screen.getByLabelText(/Title/i), { target: { value: 'Different title' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    const [, payload] = onPatch.mock.calls[0]!
    expect(payload).not.toHaveProperty('rrule')
  })

  test.each([
    ['weekly omitted BYDAY', { rrule: 'FREQ=WEEKLY;INTERVAL=1', dtstart: '2026-05-20' }],
    ['monthly omitted BYMONTHDAY', { rrule: 'FREQ=MONTHLY;INTERVAL=1', dtstart: '2026-05-20' }],
    ['yearly omitted BYMONTH', { rrule: 'FREQ=YEARLY;INTERVAL=1', dtstart: '2026-05-20' }],
  ])('template-only edit preserves DTSTART-derived defaults for %s', async (_label, overrides) => {
    const onPatch = vi.fn<PatchRecurrence>().mockResolvedValue(undefined)
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: { kind: 'edit', recurrence: { ...sample, ...overrides }, etag: '"rev-1"' },
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate: vi.fn(),
        onPatch,
      },
    })
    await fireEvent.input(screen.getByLabelText(/Title/i), { target: { value: 'Different title' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    const [, payload] = onPatch.mock.calls[0]!
    expect(payload).toEqual({ actor: 'user-a', template: { title: 'Different title' } })
  })

  test.each([
    [
      'weekly omitted BYDAY',
      { rrule: 'FREQ=WEEKLY;INTERVAL=1', dtstart: '2026-05-20' },
      'May 18, 2026',
      '2026-05-18',
      'FREQ=WEEKLY;INTERVAL=1;BYDAY=WE',
      0,
    ],
    [
      'monthly omitted BYMONTHDAY',
      { rrule: 'FREQ=MONTHLY;INTERVAL=1', dtstart: '2026-05-20' },
      'May 18, 2026',
      '2026-05-18',
      'FREQ=MONTHLY;INTERVAL=1;BYMONTHDAY=20',
      0,
    ],
    [
      'yearly omitted BYMONTH',
      { rrule: 'FREQ=YEARLY;INTERVAL=1', dtstart: '2026-05-20' },
      'June 20, 2026',
      '2026-06-20',
      'FREQ=YEARLY;INTERVAL=1;BYMONTH=5',
      1,
    ],
  ])(
    'dtstart edit preserves DTSTART-derived defaults for %s',
    async (_label, overrides, calendarLabel, nextStart, expectedRRule, nextMonths) => {
      const onPatch = vi.fn<PatchRecurrence>().mockResolvedValue(undefined)
      render(RecurrenceEditorDialog, {
        props: {
          open: true,
          mode: { kind: 'edit', recurrence: { ...sample, ...overrides }, etag: '"rev-1"' },
          actor: 'user-a',
          onClose: vi.fn(),
          onCreate: vi.fn(),
          onPatch,
        },
      })
      await pickStartDate(calendarLabel, nextMonths)
      await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
      const [, payload] = onPatch.mock.calls[0]!
      expect(payload).toEqual({ actor: 'user-a', dtstart: nextStart, rrule: expectedRRule })
    },
  )

  test('advanced mode unchanged rrule (byte-for-byte): no rrule in patch', async () => {
    const advEdit = {
      kind: 'edit' as const,
      recurrence: { ...sample, rrule: ADVANCED_LAST_WEEKDAY },
      etag: '"rev-1"',
    }
    const onPatch = vi.fn<PatchRecurrence>().mockResolvedValue(undefined)
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: advEdit,
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate: vi.fn(),
        onPatch,
      },
    })
    await fireEvent.input(screen.getByLabelText(/Title/i), { target: { value: 'Different title' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    const [, payload] = onPatch.mock.calls[0]!
    expect(payload).not.toHaveProperty('rrule')
  })

  test('toggling weekdays out of order produces canonical byDay (no spurious rrule patch)', async () => {
    // Edit-mode regression: a Recurrence with BYDAY=MO,WE,FR loaded, user
    // toggles WE off then on. The form's byDay should equal [MO,WE,FR]
    // (canonical), not [MO,FR,WE]. We assert by checking that Save stays
    // disabled (no changes detected) after the redundant toggle.
    const rec: KataRecurrence = {
      id: 9,
      uid: 'rec-9',
      project_id: 1,
      rrule: 'FREQ=WEEKLY;INTERVAL=1;BYDAY=MO,WE,FR',
      dtstart: '2026-05-20',
      timezone: 'America/Chicago',
      template_title: 'Triweekly',
      template_body: '',
      template_labels: [],
      template_metadata: {},
      next_occurrence_key: '2026-05-27',
      last_materialized_uid: undefined,
      author: 'user-a',
      revision: 1,
      created_at: '2026-05-15T12:00:00.000Z',
      updated_at: '2026-05-15T12:00:00.000Z',
    }
    const triweeklyEdit = { kind: 'edit' as const, recurrence: rec, etag: '"rev-1"' }
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: triweeklyEdit,
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate: vi.fn(),
        onPatch: vi.fn(),
      },
    })
    // Toggle WE off then on — final byDay should equal original.
    const we = screen.getAllByRole('button', { pressed: true }).find((b) => b.textContent === 'Wed')
    expect(we).toBeTruthy()
    await fireEvent.click(we!)
    await fireEvent.click(we!)
    const save = screen.getByRole<HTMLButtonElement>('button', { name: 'Save' })
    expect(save.disabled).toBe(true)
  })
})

describe('RecurrenceEditor — 412 conflict', () => {
  test('keeps the draft when the rule changes', async () => {
    const onPatch = vi
      .fn<PatchRecurrence>()
      .mockRejectedValue(Object.assign(new Error('Conflict'), { status: 412 }))
    render(RecurrenceEditorDialog, {
      props: {
        open: true,
        mode: editMode,
        actor: 'user-a',
        onClose: vi.fn(),
        onCreate: vi.fn(),
        onPatch,
      },
    })
    await fireEvent.input(screen.getByLabelText(/Title/i), { target: { value: 'My edit' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(
      screen.getByText(
        'This rule changed elsewhere. Your draft is kept. Copy it, close, and reopen the rule to see the current version.',
      ),
    ).toBeTruthy()
    expect(screen.getByLabelText<HTMLInputElement>(/Title/i).value).toBe('My edit')
    expect(onPatch).toHaveBeenCalledWith(sample, expect.anything(), '"rev-1"')
    const save = screen.getByRole<HTMLButtonElement>('button', { name: 'Save' })
    expect(save.disabled).toBe(true)
    await fireEvent.input(screen.getByLabelText(/Title/i), { target: { value: 'My revised edit' } })
    expect(save.disabled).toBe(true)
    await fireEvent.click(save)
    expect(onPatch).toHaveBeenCalledTimes(1)
  })
})
