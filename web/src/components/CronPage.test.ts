import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import { afterEach, expect, it, vi } from 'vitest'

import {
  listAllCronJobs,
  listAllCronRuns,
  listCronWorkflows,
} from '../lib/api/generated/default/default'
import type { CronRouteState } from '../lib/cron/route'
import CronPage from './CronPage.svelte'

vi.mock('../lib/api/generated/default/default', () => ({
  listAllCronJobs: vi.fn(),
  listAllCronRuns: vi.fn(),
  listCronWorkflows: vi.fn(),
}))

const alpha = { id: 1, uid: '01HZNQ7VFPK1XGD8R5MABCD4EA', name: 'example-alpha' }
const beta = { id: 2, uid: '01HZNQ7VFPK1XGD8R5MABCD4EB', name: 'example-beta' }
const projects = [alpha, beta]
const jobsRoute: CronRouteState = { tab: 'jobs', projectUIDs: [], statuses: [] }
const runsRoute: CronRouteState = { tab: 'runs', projectUIDs: [], statuses: [] }
const workflowsRoute: CronRouteState = { tab: 'workflows', projectUIDs: [], statuses: [] }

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
    definition: { enabled, trigger: { kind: 'cron', cron: '0 9 * * *' } },
  }
}

function run(uid: string, projectID: number, status: string, extra: Record<string, unknown> = {}) {
  return {
    uid,
    project_id: projectID,
    status,
    job_uid: 'job-a',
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
      jobs: [job('job-a', 'Nightly check', 1), job('job-b', 'Weekly digest', 2, false)],
      last_runs: { 'job-a': run('run-1', 1, 'failed') },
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
})

it('sends the selected projects and a repeated status filter', async () => {
  vi.mocked(listAllCronJobs).mockResolvedValue(ok({ jobs: [], last_runs: {}, projects: [] }))
  renderPage({
    route: {
      tab: 'jobs',
      projectUIDs: [beta.uid, 'unknown-uid'],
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

it('opens a job’s runs from the Jobs tab', async () => {
  vi.mocked(listAllCronJobs).mockResolvedValue(
    ok({ jobs: [job('job-a', 'Nightly check', 1)], last_runs: {}, projects: [alpha] }),
  )
  const onRoute = vi.fn()
  renderPage({ onRoute })
  await fireEvent.click(await screen.findByRole('button', { name: 'Nightly check' }))
  expect(onRoute).toHaveBeenCalledWith({
    tab: 'runs',
    projectUIDs: [],
    statuses: [],
    jobUID: 'job-a',
  })
})

it('lists one job’s runs, pages with before_uid and appends', async () => {
  vi.mocked(listAllCronRuns)
    .mockResolvedValueOnce(
      ok({ runs: [run('run-3', 1, 'failed')], projects: [alpha], next_before_uid: 'run-3' }),
    )
    .mockResolvedValueOnce(ok({ runs: [run('run-2', 2, 'succeeded')], projects: [beta] }))
  renderPage({ route: { ...runsRoute, jobUID: 'job-a' } })
  expect(await screen.findByText('summary of run-3')).toBeTruthy()
  expect(vi.mocked(listAllCronRuns).mock.calls[0]![0]).toEqual({ limit: 50, job_uid: 'job-a' })
  expect(screen.getByText('Job: Nightly check')).toBeTruthy()

  await fireEvent.click(screen.getByRole('button', { name: 'Load more' }))
  expect(await screen.findByText('summary of run-2')).toBeTruthy()
  expect(vi.mocked(listAllCronRuns).mock.calls[1]![0]).toEqual({
    limit: 50,
    job_uid: 'job-a',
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

it('notes the projects whose workflows could not be read', async () => {
  vi.mocked(listCronWorkflows).mockImplementation(async ({ projectId }) =>
    projectId === 1
      ? ok({
          workflows: [
            {
              uid: 'wf-1',
              name: 'Release checks',
              project_id: 1,
              updated_at: '2026-12-17T08:00:00Z',
              definition: { version: 1, steps: [{}, {}] },
            },
          ],
        })
      : ({ status: 403, headers: new Headers(), data: { error: { message: 'no' } } } as never),
  )
  renderPage({ route: workflowsRoute })
  const row = (await screen.findByText('Release checks')).closest('tr')!
  expect(within(row).getByText('example-alpha')).toBeTruthy()
  expect(within(row).getByText('2')).toBeTruthy()
  expect(screen.getByText(/Some projects couldn.t be read/)).toBeTruthy()
  expect(vi.mocked(listCronWorkflows).mock.calls.map(([path]) => path.projectId)).toEqual([1, 2])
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

it('ignores a read that finishes after a newer one started', async () => {
  let finishOld: (value: never) => void = () => {}
  vi.mocked(listAllCronJobs)
    .mockReturnValueOnce(new Promise((resolve) => (finishOld = resolve)))
    .mockResolvedValueOnce(
      ok({ jobs: [job('job-b', 'Fresh job', 1)], last_runs: {}, projects: [alpha] }),
    )
  const view = renderPage()
  await waitFor(() => expect(listAllCronJobs).toHaveBeenCalledTimes(1))
  await view.rerender({ refreshKey: 1 })
  expect(await screen.findByRole('button', { name: 'Fresh job' })).toBeTruthy()
  finishOld(ok({ jobs: [job('job-a', 'Stale job', 1)], last_runs: {}, projects: [alpha] }))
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
