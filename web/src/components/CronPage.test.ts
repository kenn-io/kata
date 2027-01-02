import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import { afterEach, expect, it, vi } from 'vitest'

import { listAllCronJobs, listAllCronRuns } from '../lib/api/generated/default/default'
import type { CronRouteState } from '../lib/cron/route'
import CronPage from './CronPage.svelte'

vi.mock('../lib/api/generated/default/default', () => ({
  listAllCronJobs: vi.fn(),
  listAllCronRuns: vi.fn(),
}))

const alpha = { id: 1, uid: '01HZNQ7VFPK1XGD8R5MABCD4EA', name: 'example-alpha', cronPaused: false }
const beta = { id: 2, uid: '01HZNQ7VFPK1XGD8R5MABCD4EB', name: 'example-beta', cronPaused: false }
const projects = [alpha, beta]
const jobA = '01HZNQ7VFPK1XGD8R5MABCD4EJ'
const jobB = '01HZNQ7VFPK1XGD8R5MABCD4EK'
const jobsRoute: CronRouteState = { tab: 'jobs', statuses: [] }
const runsRoute: CronRouteState = { tab: 'runs', statuses: [] }

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

function ok<T>(data: T) {
  return { status: 200, headers: new Headers(), data } as never
}

function job(uid: string, name: string, projectID: number, enabled = true) {
  return {
    uid,
    name,
    project_id: projectID,
    definition: {
      enabled,
      trigger: { kind: 'cron', cron: '0 9 * * *' },
      action: { kind: 'execute' },
    },
  }
}

function run(uid: string, projectID: number, status: string, extra: Record<string, unknown> = {}) {
  return {
    uid,
    project_id: projectID,
    status,
    job_uid: jobA,
    job_name: 'Nightly check',
    created_at: '2026-12-18T08:00:00Z',
    summary: { version: 1, message: `summary of ${uid}` },
    ...extra,
  }
}

function renderPage(props: Record<string, unknown> = {}) {
  return render(CronPage, {
    props: {
      route: jobsRoute,
      projects,
      onRoute: vi.fn(),
      onOpenIssue: vi.fn(),
      ...props,
    } as never,
  })
}

it('shows each job with its latest run status, or Never ran', async () => {
  vi.mocked(listAllCronJobs).mockResolvedValue(
    ok({
      jobs: [job(jobA, 'Nightly check', 1), job(jobB, 'Weekly digest', 2, false)],
      last_runs: { [jobA]: run('run-1', 1, 'failed') },
      projects: [alpha, beta],
    }),
  )
  renderPage()
  const failed = (await screen.findByRole('button', { name: 'Nightly check' })).closest('tr')!
  expect(within(failed).getByText('failed')).toBeTruthy()
  expect(within(failed).getByText('example-alpha')).toBeTruthy()
  expect(within(failed).getByText('0 9 * * *')).toBeTruthy()
  const never = screen.getByRole('button', { name: 'Weekly digest' }).closest('tr')!
  expect(within(never).getByText('Never ran')).toBeTruthy()
  expect(within(never).getByText('Paused')).toBeTruthy()
  expect(within(failed).queryByText('Paused')).toBeNull()
})

it('sends the selected project and a repeated status filter', async () => {
  vi.mocked(listAllCronJobs).mockResolvedValue(ok({ jobs: [], last_runs: {}, projects: [] }))
  renderPage({
    route: {
      tab: 'jobs',
      projectUID: beta.uid,
      statuses: ['failed', 'never_ran'],
    },
  })
  await waitFor(() => expect(listAllCronJobs).toHaveBeenCalled())
  expect(vi.mocked(listAllCronJobs).mock.calls[0]![0]).toEqual({
    project_ids: [2],
    status: ['failed', 'never_ran'],
  })
  expect(await screen.findByText('No cron jobs match these filters')).toBeTruthy()
})

it('drops the status filter when a job opens its runs', async () => {
  vi.mocked(listAllCronJobs).mockResolvedValue(
    ok({ jobs: [job(jobA, 'Nightly check', 1)], last_runs: {}, projects: [alpha] }),
  )
  const onRoute = vi.fn()
  renderPage({ route: { ...jobsRoute, statuses: ['failed', 'never_ran'] }, onRoute })
  await fireEvent.click(await screen.findByRole('button', { name: 'Nightly check' }))
  expect(onRoute).toHaveBeenCalledWith({
    tab: 'runs',
    statuses: [],
    jobUID: jobA,
  })
})

it('lists one job’s runs, pages with before_uid and appends', async () => {
  vi.mocked(listAllCronRuns)
    .mockResolvedValueOnce(
      ok({ runs: [run('run-3', 1, 'failed')], projects: [alpha], next_before_uid: 'run-3' }),
    )
    .mockResolvedValueOnce(ok({ runs: [run('run-2', 2, 'succeeded')], projects: [beta] }))
  renderPage({ route: { ...runsRoute, jobUID: jobA } })
  expect(await screen.findByText('summary of run-3')).toBeTruthy()
  expect(vi.mocked(listAllCronRuns).mock.calls[0]![0]).toEqual({ limit: 50, job_uid: jobA })
  expect(screen.getByText('Job: Nightly check')).toBeTruthy()

  await fireEvent.click(screen.getByRole('button', { name: 'Load more' }))
  expect(await screen.findByText('summary of run-2')).toBeTruthy()
  expect(vi.mocked(listAllCronRuns).mock.calls[1]![0]).toEqual({
    limit: 50,
    job_uid: jobA,
    before_uid: 'run-3',
  })
  expect(screen.getByText('summary of run-3')).toBeTruthy()
  expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull()
})

it('opens a run in a drawer with its full summary and a link to its issue', async () => {
  const message = 'Step one passed.\nStep two failed: the example check exited with status 2.'
  vi.mocked(listAllCronRuns).mockResolvedValue(
    ok({
      runs: [
        run('run-1', 2, 'failed', {
          issue_uid: 'issue-1',
          issue_short_id: 'ab12',
          executor_label: 'example-runner',
          summary: { version: 1, message, reason: 'check failed', trigger: 'schedule' },
        }),
      ],
      projects: [beta],
    }),
  )
  const onOpenIssue = vi.fn()
  renderPage({ route: runsRoute, onOpenIssue })
  await fireEvent.click(await screen.findByRole('button', { name: /Nightly check/ }))
  const drawer = await screen.findByRole('dialog')
  expect(within(drawer).getByText(/Step two failed: the example check exited/)).toBeTruthy()
  expect(within(drawer).getByText('check failed')).toBeTruthy()
  expect(within(drawer).getByText('example-runner')).toBeTruthy()
  await fireEvent.click(within(drawer).getByRole('button', { name: 'Open issue ab12' }))
  expect(onOpenIssue).toHaveBeenCalledWith(beta.uid, 'issue-1')
})

it('offers a retry when the read fails', async () => {
  vi.mocked(listAllCronJobs)
    .mockResolvedValueOnce({
      status: 500,
      headers: new Headers(),
      data: { error: { code: 'internal', message: 'boom' } },
    } as never)
    .mockResolvedValueOnce(ok({ jobs: [], last_runs: {}, projects: [] }))
  renderPage()
  await fireEvent.click(await screen.findByRole('button', { name: 'Try again' }))
  expect(await screen.findByText('No cron jobs in readable projects')).toBeTruthy()
})

it('reports a non-envelope error body by its HTTP status, not as unreachable', async () => {
  const plain = (status: number, data: unknown) =>
    ({ status, headers: new Headers(), data }) as never
  vi.mocked(listAllCronJobs).mockResolvedValue(plain(404, '404 page not found'))
  vi.mocked(listAllCronRuns).mockResolvedValue(plain(502, undefined))
  for (const [route, status] of [
    [jobsRoute, '404'],
    [runsRoute, '502'],
  ] as const) {
    renderPage({ route })
    expect(await screen.findByText(`Can't load cron ${route.tab}`)).toBeTruthy()
    expect(screen.getByText(new RegExp(status))).toBeTruthy()
    expect(screen.queryByText(/network/i)).toBeNull()
    cleanup()
  }
})

it('ignores a read that finishes after a newer one started', async () => {
  let finishOld: (value: never) => void = () => {}
  vi.mocked(listAllCronJobs)
    .mockReturnValueOnce(new Promise((resolve) => (finishOld = resolve)))
    .mockResolvedValueOnce(
      ok({ jobs: [job(jobB, 'Fresh job', 1)], last_runs: {}, projects: [alpha] }),
    )
  const view = renderPage()
  await waitFor(() => expect(listAllCronJobs).toHaveBeenCalledTimes(1))
  await view.rerender({ route: { ...jobsRoute, statuses: ['failed'] } })
  expect(await screen.findByRole('button', { name: 'Fresh job' })).toBeTruthy()
  finishOld(ok({ jobs: [job(jobA, 'Stale job', 1)], last_runs: {}, projects: [alpha] }))
  await new Promise((resolve) => setTimeout(resolve))
  expect(screen.queryByRole('button', { name: 'Stale job' })).toBeNull()
  expect(screen.getByRole('button', { name: 'Fresh job' })).toBeTruthy()
})

it('aborts the read when the page closes', async () => {
  vi.mocked(listAllCronJobs).mockReturnValue(new Promise(() => {}))
  const view = renderPage()
  await waitFor(() => expect(listAllCronJobs).toHaveBeenCalled())
  const signal = vi.mocked(listAllCronJobs).mock.calls[0]![1]!.signal as AbortSignal
  expect(signal.aborted).toBe(false)
  view.unmount()
  expect(signal.aborted).toBe(true)
})

it('says a running run is stale on Jobs, Runs and in the drawer', async () => {
  const stale = {
    staleness: { basis: 'default', stale: true, stale_at: '2026-12-18T09:00:00Z' },
  }
  vi.mocked(listAllCronJobs).mockResolvedValue(
    ok({
      jobs: [job(jobA, 'Nightly check', 1)],
      last_runs: { [jobA]: run('run-1', 1, 'running', stale) },
      projects: [alpha],
    }),
  )
  vi.mocked(listAllCronRuns).mockResolvedValue(
    ok({ runs: [run('run-1', 1, 'running', stale)], projects: [alpha] }),
  )
  const jobs = renderPage()
  const last = (await screen.findByRole('button', { name: 'Nightly check' })).closest('tr')!
  expect(within(last).getByText('running · stale')).toBeTruthy()
  jobs.unmount()

  renderPage({ route: runsRoute })
  const row = (await screen.findByRole('button', { name: /Nightly check/ })).closest('tr')!
  expect(within(row).getByText('running · stale')).toBeTruthy()
  await fireEvent.click(within(row).getByRole('button', { name: /Nightly check/ }))
  const drawer = await screen.findByRole('dialog')
  expect(within(drawer).getByText('running · stale')).toBeTruthy()
})

it('names the job in the Runs chip from the runs, then the Jobs list, never its UID', async () => {
  vi.mocked(listAllCronJobs).mockResolvedValue(
    ok({ jobs: [job(jobA, 'Nightly check', 1)], last_runs: {}, projects: [alpha] }),
  )
  vi.mocked(listAllCronRuns).mockResolvedValue(ok({ runs: [], projects: [] }))
  const unknown = '01HZNQ7VFPK1XGD8R5MABCD4EY'
  const view = renderPage({ route: { ...runsRoute, jobUID: unknown } })
  expect(await screen.findByText('Job: Selected job')).toBeTruthy()
  expect(screen.queryByText(new RegExp(unknown))).toBeNull()
  view.unmount()

  const jobs = renderPage()
  await screen.findByRole('button', { name: 'Nightly check' })
  await jobs.rerender({ route: { ...runsRoute, jobUID: jobA } })
  expect(await screen.findByText('Job: Nightly check')).toBeTruthy()
  jobs.unmount()

  vi.mocked(listAllCronRuns).mockResolvedValue(
    ok({ runs: [run('run-1', 1, 'failed', { job_name: 'Run-named job' })], projects: [alpha] }),
  )
  renderPage({ route: { ...runsRoute, jobUID: jobA } })
  expect(await screen.findByText('Job: Run-named job')).toBeTruthy()
})

it('reads every project once an unavailable project filter is cleared', async () => {
  vi.mocked(listAllCronJobs).mockResolvedValue(
    ok({ jobs: [job(jobA, 'Nightly check', 1)], last_runs: {}, projects: [alpha] }),
  )
  vi.mocked(listAllCronRuns).mockResolvedValue(
    ok({ runs: [run('run-1', 1, 'failed')], projects: [alpha] }),
  )
  const missing = '01HZNQ7VFPK1XGD8R5MABCD4EC'
  for (const route of [jobsRoute, runsRoute]) {
    const view = renderPage({ route: { ...route, projectUID: missing } })
    await screen.findByText(`No cron ${route.tab} match these filters`)
    await view.rerender({ projects: [...projects] })
    await new Promise((resolve) => setTimeout(resolve))
    const read = route.tab === 'jobs' ? listAllCronJobs : listAllCronRuns
    expect(read).not.toHaveBeenCalled()
    await view.rerender({ route })
    expect(await screen.findByRole('button', { name: /Nightly check/ })).toBeTruthy()
    expect(read).toHaveBeenCalledTimes(1)
    cleanup()
  }
})

it('does not reread Jobs or Runs when only the catalog changes', async () => {
  vi.mocked(listAllCronJobs).mockResolvedValue(ok({ jobs: [], last_runs: {}, projects: [] }))
  vi.mocked(listAllCronRuns).mockResolvedValue(ok({ runs: [], projects: [] }))
  const grown = [...projects, { id: 3, uid: 'u3', name: 'example-gamma', cronPaused: false }]

  const jobs = renderPage()
  await screen.findByText('No cron jobs in readable projects')
  await jobs.rerender({ projects: grown })
  await new Promise((resolve) => setTimeout(resolve))
  expect(listAllCronJobs).toHaveBeenCalledTimes(1)
  jobs.unmount()

  const runs = renderPage({ route: runsRoute })
  await screen.findByText('No cron runs in readable projects')
  await runs.rerender({ projects: grown })
  await new Promise((resolve) => setTimeout(resolve))
  expect(listAllCronRuns).toHaveBeenCalledTimes(1)
})

it('shows run times as dates, not raw timestamps', async () => {
  vi.mocked(listAllCronRuns).mockResolvedValue(
    ok({
      runs: [
        run('run-1', 1, 'failed', {
          started_at: '2026-12-18T09:00:00Z',
          ended_at: '2026-12-18T09:01:00Z',
        }),
      ],
      projects: [alpha],
    }),
  )
  renderPage({ route: runsRoute })
  await fireEvent.click(await screen.findByRole('button', { name: /Nightly check/ }))
  const drawer = await screen.findByRole('dialog')
  expect(within(drawer).queryByText(/2026-12-18T/)).toBeNull()
})

it('shows why each step failed when the run has no summary message', async () => {
  vi.mocked(listAllCronRuns).mockResolvedValue(
    ok({
      runs: [
        run('run-1', 1, 'failed', {
          summary: {
            version: 2,
            steps: [
              { key: 'fetch', status: 'succeeded', exit_code: 0 },
              { key: 'build', status: 'failed', exit_code: 2, message: 'Disk is full' },
              { key: 'deploy', status: 'skipped', reason: 'dependency_failed' },
            ],
          },
        }),
      ],
      projects: [alpha],
    }),
  )
  renderPage({ route: runsRoute })
  await fireEvent.click(await screen.findByRole('button', { name: /Nightly check/ }))
  const drawer = await screen.findByRole('dialog')
  const steps = within(drawer).getAllByRole('listitem')
  expect(steps.map((step) => step.textContent?.replace(/\s+/g, ' ').trim())).toEqual([
    'fetch succeeded · exit 0',
    'build failed · exit 2 Disk is full',
    'deploy skipped · dependency_failed',
  ])
  expect(within(drawer).queryByText('No run summary was recorded.')).toBeNull()
})

it('lets Load more send again after a refresh drops a pending page', async () => {
  let finishStale: (value: never) => void = () => {}
  vi.mocked(listAllCronRuns)
    .mockResolvedValueOnce(
      ok({ runs: [run('run-3', 1, 'failed')], projects: [alpha], next_before_uid: 'run-3' }),
    )
    .mockReturnValueOnce(new Promise((resolve) => (finishStale = resolve)))
    .mockResolvedValueOnce(
      ok({ runs: [run('run-4', 1, 'failed')], projects: [alpha], next_before_uid: 'run-4' }),
    )
    .mockResolvedValueOnce(ok({ runs: [run('run-2', 1, 'succeeded')], projects: [alpha] }))
  renderPage({ route: runsRoute })
  await fireEvent.click(await screen.findByRole('button', { name: 'Load more' }))
  await waitFor(() => expect(listAllCronRuns).toHaveBeenCalledTimes(2))
  await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
  expect(await screen.findByText('summary of run-4')).toBeTruthy()
  finishStale(ok({ runs: [run('run-1', 1, 'failed')], projects: [alpha] }))
  await new Promise((resolve) => setTimeout(resolve))
  const more = screen.getByRole('button', { name: 'Load more' })
  expect((more as HTMLButtonElement).disabled).toBe(false)
  await fireEvent.click(more)
  await waitFor(() => expect(listAllCronRuns).toHaveBeenCalledTimes(4))
  expect(vi.mocked(listAllCronRuns).mock.calls[3]![0]).toEqual({ limit: 50, before_uid: 'run-4' })
})

it('labels a run and a job by the response projects when the catalog lacks their project', async () => {
  const hidden = { id: 9, uid: '01HZNQ7VFPK1XGD8R5MABCD4EH', name: 'example-hidden' }
  vi.mocked(listAllCronRuns).mockResolvedValue(
    ok({
      runs: [run('run-1', 9, 'failed', { issue_uid: 'issue-1', issue_short_id: 'ab12' })],
      projects: [hidden],
    }),
  )
  const onOpenIssue = vi.fn()
  const runs = renderPage({ route: runsRoute, onOpenIssue })
  const runRow = (await screen.findByRole('button', { name: /Nightly check/ })).closest('tr')!
  expect(within(runRow).getByText('example-hidden')).toBeTruthy()
  await fireEvent.click(within(runRow).getByRole('button', { name: 'ab12' }))
  expect(onOpenIssue).toHaveBeenCalledWith(hidden.uid, 'issue-1')
  runs.unmount()

  vi.mocked(listAllCronJobs).mockResolvedValue(
    ok({ jobs: [job(jobA, 'Nightly check', 9)], last_runs: {}, projects: [hidden] }),
  )
  renderPage()
  const jobRow = (await screen.findByRole('button', { name: 'Nightly check' })).closest('tr')!
  expect(within(jobRow).getByText('example-hidden')).toBeTruthy()
})

it('refuses a daemon that reports no run history, naming the version it needs', async () => {
  vi.mocked(listAllCronJobs).mockResolvedValue(
    ok({ jobs: [job(jobA, 'Nightly check', 1)], projects: [alpha] }),
  )
  renderPage()
  expect(await screen.findByText('Cron jobs need a daemon with API 0.117 or later')).toBeTruthy()
  expect(screen.queryByRole('button', { name: 'Nightly check' })).toBeNull()
})

it('says a job Kata delivers itself creates issues, not that it never ran', async () => {
  const native = job(jobA, 'Weekly review', 1)
  const announcement = job(jobB, 'Release notice', 1)
  vi.mocked(listAllCronJobs).mockResolvedValue(
    ok({
      jobs: [
        {
          ...native,
          definition: {
            ...native.definition,
            action: { kind: 'notify' },
            issue: { kind: 'per-run' },
          },
        },
        { ...announcement, definition: { ...announcement.definition, action: { kind: 'notify' } } },
      ],
      last_runs: {},
      projects: [alpha],
    }),
  )
  renderPage()
  const row = (await screen.findByRole('button', { name: 'Weekly review' })).closest('tr')!
  expect(within(row).getByText('Creates issues')).toBeTruthy()
  expect(within(row).queryByText('Never ran')).toBeNull()
  const other = screen.getByRole('button', { name: 'Release notice' }).closest('tr')!
  expect(within(other).getByText('Never ran')).toBeTruthy()
})

it('marks the jobs of a paused project, and clears the mark when it resumes', async () => {
  vi.mocked(listAllCronJobs).mockResolvedValue(
    ok({
      jobs: [job(jobA, 'Nightly check', 1), job(jobB, 'Weekly digest', 2)],
      last_runs: {},
      projects: [
        { id: alpha.id, uid: alpha.uid, name: alpha.name },
        { id: beta.id, uid: beta.uid, name: beta.name },
      ],
    }),
  )
  const view = renderPage({ projects: [{ ...alpha, cronPaused: true }, beta] })
  const paused = (await screen.findByRole('button', { name: 'Nightly check' })).closest('tr')!
  expect(within(paused).getByText('Project paused')).toBeTruthy()
  const running = screen.getByRole('button', { name: 'Weekly digest' }).closest('tr')!
  expect(within(running).queryByText('Project paused')).toBeNull()
  await view.rerender({ projects })
  expect(screen.queryByText('Project paused')).toBeNull()
})
