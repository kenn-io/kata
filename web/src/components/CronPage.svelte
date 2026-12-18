<script lang="ts">
  import {
    Button,
    Chip,
    DetailDrawer,
    EmptyState,
    FilterDropdown,
    LoadError,
    SegmentedControl,
    SelectDropdown,
    Spinner,
    StatusDot,
    Table,
  } from '@kenn-io/kit-ui'
  import { untrack } from 'svelte'

  import {
    listAllCronJobs,
    listAllCronRuns,
    listCronWorkflows,
  } from '../lib/api/generated/default/default'
  import type { CronFleetProject, CronJob, CronRun, CronWorkflow } from '../lib/api/generated'
  import { runStatus, scheduleText } from '../lib/cron/format'
  import {
    cronStatusesFor,
    isRunStatus,
    type CronRouteState,
    type CronStatus,
    type CronTab,
  } from '../lib/cron/route'
  import { formatDateTime, relativeTime } from '../lib/kata/dates'

  interface Props {
    route: CronRouteState
    /** The projects this session can read. */
    projects: readonly { id: number; uid: string; name: string }[]
    onRoute: (next: CronRouteState) => void
    onOpenIssue: (projectUID: string, issueUID: string) => void
  }

  let { route, projects, onRoute, onOpenIssue }: Props = $props()

  interface JobRow {
    job: CronJob
    last: CronRun | undefined
  }
  interface Failure {
    code: string | number | undefined
    message: string | undefined
    unreachable: boolean
  }

  const pageSize = 50

  let jobs = $state<JobRow[]>([])
  let runs = $state<CronRun[]>([])
  let nextBeforeUID = $state<string | undefined>()
  let workflows = $state<CronWorkflow[]>([])
  let fleetProjects = $state<CronFleetProject[]>([])
  let partial = $state(false)
  let held = $state(false)
  let loading = $state(true)
  let loadingMore = $state(false)
  let moreFailed = $state(false)
  let failure = $state<Failure | undefined>()
  let reloads = $state(0)
  let selected = $state<CronRun | undefined>()
  let generation = 0

  const projectIDs = $derived(
    route.projectUIDs.flatMap((uid) => {
      const project = projects.find((candidate) => candidate.uid === uid)
      return project ? [project.id] : []
    }),
  )
  // The reads depend on this key rather than on the arrays behind it, so a
  // snapshot refresh that leaves the filters alone does not reload the page.
  // Only Workflows reads once per project, so only it follows the catalog.
  const readKey = $derived(
    JSON.stringify([
      route.tab,
      projectIDs,
      route.statuses,
      route.jobUID ?? '',
      route.tab === 'workflows' ? projects.map((project) => project.id) : [],
    ]),
  )
  const filtered = $derived(
    route.projectUIDs.length > 0 || route.statuses.length > 0 || route.jobUID !== undefined,
  )
  // Never the job's UID: a reload into the filter has neither list loaded.
  const jobName = $derived(
    runs.find((run) => run.job_uid === route.jobUID)?.job_name ??
      jobs.find((row) => row.job.uid === route.jobUID)?.job.name ??
      'Selected job',
  )

  function projectName(id: number): string {
    return (
      projects.find((project) => project.id === id)?.name ??
      fleetProjects.find((project) => project.id === id)?.name ??
      `Project ${id}`
    )
  }

  function projectUID(id: number): string | undefined {
    return (
      projects.find((project) => project.id === id)?.uid ??
      fleetProjects.find((project) => project.id === id)?.uid
    )
  }

  class ReadFailure extends Error {
    constructor(
      readonly status: number,
      message: string,
    ) {
      super(message)
    }
  }

  function describeFailure(error: unknown): Failure {
    if (error instanceof ReadFailure) {
      return { code: error.status, message: error.message, unreachable: false }
    }
    return { code: undefined, message: undefined, unreachable: true }
  }

  function runParams(before?: string) {
    return {
      limit: pageSize,
      ...(projectIDs.length > 0 ? { project_ids: projectIDs } : {}),
      ...(route.statuses.length > 0 ? { status: route.statuses.filter(isRunStatus) } : {}),
      ...(route.jobUID ? { job_uid: route.jobUID } : {}),
      ...(before ? { before_uid: before } : {}),
    }
  }

  async function read(current: number, signal: AbortSignal): Promise<void> {
    // A project in the address that this session cannot read selects nothing:
    // asking with no project ids would list every project instead.
    if (route.projectUIDs.length > 0 && projectIDs.length === 0) {
      jobs = []
      runs = []
      workflows = []
      nextBeforeUID = undefined
      return
    }
    if (route.tab === 'jobs') {
      const result = await listAllCronJobs(
        {
          ...(projectIDs.length > 0 ? { project_ids: projectIDs } : {}),
          ...(route.statuses.length > 0 ? { status: route.statuses } : {}),
        },
        { signal },
      )
      if (result.status !== 200) throw new ReadFailure(result.status, result.data.error.message)
      if (current !== generation) return
      const { data } = result
      jobs = data.jobs.map((job) => ({ job, last: data.last_runs[job.uid] }))
      fleetProjects = data.projects
    } else if (route.tab === 'runs') {
      const result = await listAllCronRuns(runParams(), { signal })
      if (result.status !== 200) throw new ReadFailure(result.status, result.data.error.message)
      if (current !== generation) return
      runs = result.data.runs
      nextBeforeUID = result.data.next_before_uid
      fleetProjects = result.data.projects
    } else {
      const targets =
        projectIDs.length > 0
          ? projects.filter((project) => projectIDs.includes(project.id))
          : projects
      const settled = await Promise.allSettled(
        targets.map((project) =>
          listCronWorkflows({ projectId: project.id }, undefined, { signal }),
        ),
      )
      if (current !== generation) return
      const found: CronWorkflow[] = []
      let failed: unknown
      let failures = 0
      let anyHeld = false
      for (const outcome of settled) {
        if (outcome.status === 'fulfilled' && outcome.value.status === 200) {
          found.push(...outcome.value.data.workflows)
          anyHeld ||= (outcome.value.data.held_workflow_uids?.length ?? 0) > 0
          continue
        }
        failures++
        failed ??=
          outcome.status === 'rejected'
            ? outcome.reason
            : new ReadFailure(outcome.value.status, 'The project could not be read')
      }
      if (failures > 0 && failures === settled.length) throw failed
      workflows = found
      partial = failures > 0
      held = anyHeld
    }
  }

  $effect(() => {
    void readKey
    void reloads
    const controller = new AbortController()
    const current = ++generation
    untrack(() => {
      loading = true
      failure = undefined
      moreFailed = false
      partial = false
      held = false
      selected = undefined
      read(current, controller.signal)
        .catch((error: unknown) => {
          if (current === generation) failure = describeFailure(error)
        })
        .finally(() => {
          if (current === generation) loading = false
        })
    })
    return () => {
      controller.abort()
      generation++
    }
  })

  async function loadMore(): Promise<void> {
    const before = nextBeforeUID
    if (!before || loadingMore) return
    const current = generation
    loadingMore = true
    moreFailed = false
    try {
      const result = await listAllCronRuns(runParams(before))
      if (result.status !== 200) throw new ReadFailure(result.status, result.data.error.message)
      if (current !== generation) return
      const seen = new Set(runs.map((run) => run.uid))
      runs = [...runs, ...result.data.runs.filter((run) => !seen.has(run.uid))]
      nextBeforeUID = result.data.next_before_uid
      fleetProjects = result.data.projects
    } catch {
      if (current === generation) moreFailed = true
    } finally {
      if (current === generation) loadingMore = false
    }
  }

  function changeTab(tab: CronTab): void {
    const allowed = cronStatusesFor(tab)
    onRoute({
      tab,
      projectUIDs: route.projectUIDs,
      statuses: tab === 'workflows' ? [] : route.statuses.filter((s) => allowed.includes(s)),
    })
  }

  function changeProject(uid: string): void {
    onRoute({ ...route, projectUIDs: uid ? [uid] : [] })
  }

  function toggleStatus(status: CronStatus): void {
    onRoute({
      ...route,
      statuses: route.statuses.includes(status)
        ? route.statuses.filter((value) => value !== status)
        : [...route.statuses, status],
    })
  }

  function openJobRuns(job: CronJob): void {
    onRoute({
      tab: 'runs',
      projectUIDs: route.projectUIDs,
      // Status filters a job by its latest run on Jobs, but a run by itself on
      // Runs, so it does not carry over.
      statuses: [],
      jobUID: job.uid,
    })
  }

  function clearJob(): void {
    onRoute({ tab: route.tab, projectUIDs: route.projectUIDs, statuses: route.statuses })
  }

  function firstLine(run: CronRun): string {
    return run.summary.message?.split('\n', 1)[0] ?? ''
  }

  function moment(iso: string | undefined): string {
    return iso ? formatDateTime(iso) : '-'
  }

  function when(run: CronRun | undefined): string {
    return run ? relativeTime(run.ended_at ?? run.started_at ?? run.created_at) : ''
  }

  const emptyTitle = $derived(
    `No cron ${route.tab} ${filtered ? 'match these filters' : 'in readable projects'}`,
  )
</script>

<section class="cron-page" aria-label="Cron">
  <header>
    <h2>Cron</h2>
    <Button label="Refresh" disabled={loading} onclick={() => reloads++} />
  </header>
  <div class="tabs">
    <SegmentedControl
      ariaLabel="Cron views"
      options={[
        { value: 'jobs', label: 'Jobs' },
        { value: 'runs', label: 'Runs' },
        { value: 'workflows', label: 'Workflows' },
      ]}
      value={route.tab}
      onchange={(value) => changeTab(value as CronTab)}
    />
  </div>
  <div class="filters">
    <SelectDropdown
      title="Project"
      value={route.projectUIDs.length === 1 ? route.projectUIDs[0]! : ''}
      options={[
        { value: '', label: 'All projects' },
        ...projects.map((project) => ({ value: project.uid, label: project.name })),
      ]}
      onchange={changeProject}
    />
    {#if route.tab !== 'workflows'}
      <FilterDropdown
        label="Status"
        badgeCount={route.statuses.length}
        sections={[
          {
            items: cronStatusesFor(route.tab).map((status) => ({
              id: status,
              label: status === 'never_ran' ? 'Never ran' : status,
              active: route.statuses.includes(status),
              onSelect: () => toggleStatus(status),
            })),
          },
        ]}
        onDeselectAll={() => onRoute({ ...route, statuses: [] })}
      />
    {/if}
    {#if route.tab === 'runs' && route.jobUID}
      <Chip interactive uppercase={false} ariaLabel="Clear job filter" onclick={clearJob}>
        <span>Job: {jobName}</span><span aria-hidden="true"> ×</span>
      </Chip>
    {/if}
  </div>

  {#if loading}
    <div class="state" role="status"><Spinner size={20} label="Loading cron" /></div>
  {:else if failure}
    <LoadError
      title={`Can't load cron ${route.tab}`}
      code={failure.code}
      unreachable={failure.unreachable}
      message={failure.message}
      align="top"
      onretry={() => reloads++}
    />
  {:else if route.tab === 'jobs' ? jobs.length === 0 : route.tab === 'runs' ? runs.length === 0 : workflows.length === 0}
    <EmptyState align="top" title={emptyTitle} />
  {:else}
    <div class="table-scroll">
      {#if route.tab === 'jobs'}
        <Table bare unsorted aria-label="Cron jobs">
          <thead>
            <tr><th>Last run</th><th>Job</th><th>Project</th><th>Schedule</th></tr>
          </thead>
          <tbody>
            {#each jobs as { job, last } (job.uid)}
              <tr>
                <td>
                  {#if last}
                    {@const status = runStatus(last)}
                    <StatusDot status={status.dot} label={status.label} />
                    <span class="gap">{status.label}</span>
                    <span class="muted gap" title={last.ended_at ?? last.created_at}
                      >{when(last)}</span
                    >
                  {:else}
                    <span class="muted">Never ran</span>
                  {/if}
                </td>
                <td>
                  <button type="button" class="link" onclick={() => openJobRuns(job)}
                    >{job.name}</button
                  >
                  {#if !job.definition.enabled}<span class="muted gap">Disabled</span>{/if}
                </td>
                <td>{projectName(job.project_id)}</td>
                <td>{scheduleText(job.definition.trigger)}</td>
              </tr>
            {/each}
          </tbody>
        </Table>
      {:else if route.tab === 'runs'}
        <Table bare unsorted aria-label="Cron runs">
          <thead>
            <tr
              ><th>Status</th><th>Job or workflow</th><th>Project</th><th>Recorded</th><th
                >Summary</th
              ><th>Issue</th></tr
            >
          </thead>
          <tbody>
            {#each runs as run (run.uid)}
              {@const status = runStatus(run)}
              <tr>
                <td>
                  <StatusDot status={status.dot} label={status.label} />
                  <span class="gap">{status.label}</span>
                </td>
                <td>
                  <button type="button" class="link" onclick={() => (selected = run)}
                    >{run.job_name ?? run.workflow_name ?? run.job_uid ?? run.uid}</button
                  >
                </td>
                <td>{projectName(run.project_id)}</td>
                <td class="muted" title={run.created_at}>{relativeTime(run.created_at)}</td>
                <td class="summary">{firstLine(run)}</td>
                <td>
                  {#if run.issue_uid && projectUID(run.project_id)}
                    <button
                      type="button"
                      class="link"
                      onclick={() => onOpenIssue(projectUID(run.project_id)!, run.issue_uid!)}
                      >{run.issue_short_id ?? 'Issue'}</button
                    >
                  {/if}
                </td>
              </tr>
            {/each}
          </tbody>
        </Table>
      {:else}
        <Table bare unsorted aria-label="Cron workflows">
          <thead>
            <tr><th>Name</th><th>Project</th><th>Steps</th><th>Updated</th></tr>
          </thead>
          <tbody>
            {#each workflows as workflow (workflow.uid)}
              <tr>
                <td>{workflow.name}</td>
                <td>{projectName(workflow.project_id)}</td>
                <td>{workflow.definition.steps.length}</td>
                <td class="muted" title={workflow.updated_at}
                  >{relativeTime(workflow.updated_at)}</td
                >
              </tr>
            {/each}
          </tbody>
        </Table>
      {/if}
    </div>
    {#if partial}
      <p class="note" role="status">
        Some projects couldn't be read, so their workflows are not listed.
      </p>
    {/if}
    {#if held}
      <p class="note" role="status">
        Some workflows are held and not listed. Read them with the CLI.
      </p>
    {/if}
    {#if route.tab === 'runs' && nextBeforeUID}
      <div class="more">
        <Button
          label="Load more"
          disabled={loadingMore}
          busy={loadingMore}
          onclick={() => void loadMore()}
        />
        {#if moreFailed}<span class="note" role="status">Couldn't load more runs.</span>{/if}
      </div>
    {/if}
  {/if}

  {#if selected}
    {@const run = selected}
    {@const status = runStatus(run)}
    <DetailDrawer title="Run detail" ariaLabel="Run detail" onclose={() => (selected = undefined)}>
      <div class="run-detail">
        <p class="status">
          <StatusDot status={status.dot} label={status.label} /><strong>{status.label}</strong>
        </p>
        <p class="message">{run.summary.message ?? 'No run summary was recorded.'}</p>
        <dl>
          {#if run.summary.reason}<dt>Reason</dt>
            <dd>{run.summary.reason}</dd>{/if}
          <dt>{run.workflow_name && !run.job_name ? 'Workflow' : 'Job'}</dt>
          <dd>{run.job_name ?? run.workflow_name ?? '-'}</dd>
          <dt>Project</dt>
          <dd>{projectName(run.project_id)}</dd>
          {#if run.summary.trigger}<dt>Trigger</dt>
            <dd>{run.summary.trigger}</dd>{/if}
          {#if run.executor_label}<dt>Executor</dt>
            <dd>{run.executor_label}</dd>{/if}
          <dt>Started</dt>
          <dd>{moment(run.started_at)}</dd>
          <dt>Ended</dt>
          <dd>{moment(run.ended_at)}</dd>
          <dt>Recorded</dt>
          <dd>{moment(run.created_at)}</dd>
        </dl>
        {#if run.issue_uid && projectUID(run.project_id)}
          <Button
            label={`Open issue ${run.issue_short_id ?? ''}`.trim()}
            onclick={() => onOpenIssue(projectUID(run.project_id)!, run.issue_uid!)}
          />
        {/if}
      </div>
    </DetailDrawer>
  {/if}
</section>

<style>
  .cron-page {
    flex: 1;
    display: flex;
    flex-direction: column;
    gap: var(--space-4);
    min-width: 0;
    height: 100%;
    padding: var(--space-5);
    overflow: auto;
  }
  header {
    display: flex;
    align-items: center;
    justify-content: space-between;
  }
  h2 {
    margin: 0;
  }
  .tabs {
    align-self: flex-start;
    max-width: 100%;
  }
  .filters {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-3);
  }
  .state {
    display: flex;
    justify-content: center;
    padding: var(--space-6);
  }
  .table-scroll {
    overflow-x: auto;
  }
  .table-scroll :global(table) {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--font-size-sm);
  }
  th,
  td {
    padding: var(--space-3);
    border-bottom: 1px solid var(--border-muted);
    text-align: left;
    white-space: nowrap;
  }
  th {
    color: var(--text-muted);
    font-weight: 500;
  }
  .muted,
  .note {
    color: var(--text-muted);
  }
  .gap {
    margin-left: var(--space-2);
  }
  .summary {
    max-width: 32ch;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .link {
    padding: 0;
    border: 0;
    background: transparent;
    color: var(--accent-blue);
    font: inherit;
    cursor: pointer;
    text-align: left;
  }
  .link:hover {
    text-decoration: underline;
  }
  .more {
    display: flex;
    align-items: center;
    gap: var(--space-3);
  }
  .note {
    margin: 0;
    font-size: var(--font-size-sm);
  }
  .run-detail {
    display: flex;
    flex-direction: column;
    gap: var(--space-4);
    padding: var(--space-4);
    overflow-wrap: anywhere;
  }
  .status {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    margin: 0;
  }
  .message {
    margin: 0;
    white-space: pre-wrap;
  }
  dl {
    display: grid;
    grid-template-columns: auto minmax(0, 1fr);
    gap: var(--space-2) var(--space-4);
    margin: 0;
  }
  dt {
    color: var(--text-muted);
  }
  dd {
    margin: 0;
  }
  @media (max-width: 640px) {
    .cron-page {
      padding: var(--space-3);
    }
  }
</style>
