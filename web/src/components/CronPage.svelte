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
  import type { CronJob, CronRun, CronWorkflow } from '../lib/api/generated'
  import type { ListAllCronRunsStatusItem } from '../lib/api/generated/models'
  import { runStatus, scheduleText } from '../lib/cron/format'
  import {
    cronStatusesFor,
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
  type FleetProject = Props['projects'][number]
  interface Failure {
    code: string | number | undefined
    message: string | undefined
    unreachable: boolean
  }

  const pageSize = 50

  let jobs = $state<JobRow[]>([])
  let runs = $state<CronRun[]>([])
  let nextBeforeUID = $state<string | undefined>()
  // The projects the fleet reads answered with; the catalog omits some readable ones.
  let fleetProjects = $state<readonly FleetProject[]>([])
  let workflows = $state<CronWorkflow[]>([])
  let partial = $state(false)
  let held = $state(false)
  // A daemon older than API 0.117 sends no last_runs, so Jobs cannot tell a
  // job that never ran from one whose runs it did not report.
  let historyUnavailable = $state(false)
  let loading = $state(true)
  let loadingMore = $state(false)
  let moreFailed = $state(false)
  let failure = $state<Failure | undefined>()
  let reloads = $state(0)
  let selected = $state<CronRun | undefined>()
  let generation = 0

  const projectIDs = $derived.by(() => {
    const project = projects.find((candidate) => candidate.uid === route.projectUID)
    return project ? [project.id] : []
  })
  // The reads depend on this key rather than on the arrays behind it, so a
  // snapshot refresh that leaves the filters alone does not reload the page.
  // Only Workflows reads once per project, so only it follows the catalog.
  // An unreadable project and All projects both have no ids, so the key
  // tells them apart: clearing that filter must read every project.
  const readKey = $derived(
    JSON.stringify([
      route.tab,
      route.projectUID === undefined ? null : projectIDs,
      route.statuses,
      route.jobUID ?? '',
      route.tab === 'workflows' ? projects.map((project) => project.id) : [],
    ]),
  )
  const filtered = $derived(
    route.projectUID !== undefined || route.statuses.length > 0 || route.jobUID !== undefined,
  )
  // Never the job's UID: a reload into the filter has neither list loaded.
  const jobName = $derived(
    runs.find((run) => run.job_uid === route.jobUID)?.job_name ??
      jobs.find((row) => row.job.uid === route.jobUID)?.job.name ??
      'Selected job',
  )

  // Jobs and Runs rows name their project from the fleet response; Workflows use the catalog.
  const labelled = $derived(route.tab === 'workflows' ? projects : fleetProjects)

  function projectName(id: number): string {
    return labelled.find((project) => project.id === id)?.name ?? `Project ${id}`
  }

  function projectUID(id: number): string | undefined {
    return labelled.find((project) => project.id === id)?.uid
  }

  class ReadFailure extends Error {
    constructor(
      readonly status: number | undefined,
      message: string | undefined,
    ) {
      super(message)
    }
  }

  /** Fails a read the daemon answered with anything but 200, by its HTTP status. */
  function failRead(result: { status: number; data: unknown }): never {
    // An error body is not always the daemon's envelope: a proxy or router may
    // answer with plain text or nothing, and that still is a server that answered.
    const envelope = result.data as { error?: { message?: unknown } } | undefined
    const message = envelope?.error?.message
    throw new ReadFailure(result.status, typeof message === 'string' ? message : undefined)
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
      // On Runs the address parse, the tab change and the Status menu admit only
      // run statuses, so the Jobs-only `never_ran` never reaches this read.
      ...(route.statuses.length > 0
        ? { status: route.statuses as ListAllCronRunsStatusItem[] }
        : {}),
      ...(route.jobUID ? { job_uid: route.jobUID } : {}),
      ...(before ? { before_uid: before } : {}),
    }
  }

  async function settleLimited<T, R>(
    items: readonly T[],
    limit: number,
    task: (item: T) => Promise<R>,
  ): Promise<PromiseSettledResult<R>[]> {
    const settled = new Array<PromiseSettledResult<R>>(items.length)
    let next = 0
    const worker = async () => {
      while (next < items.length) {
        const index = next++
        settled[index] = await task(items[index]!).then(
          (value) => ({ status: 'fulfilled', value }) as const,
          (reason: unknown) => ({ status: 'rejected', reason }) as const,
        )
      }
    }
    await Promise.all(Array.from({ length: Math.min(limit, items.length) }, worker))
    return settled
  }

  async function read(current: number, signal: AbortSignal): Promise<void> {
    // A project in the address that this session cannot read selects nothing:
    // asking with no project ids would list every project instead.
    if (route.projectUID !== undefined && projectIDs.length === 0) {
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
      if (result.status !== 200) failRead(result)
      if (current !== generation) return
      const { data } = result
      // A daemon older than API 0.117 sends no last_runs, and ignores the Status
      // filter: refuse the read rather than show every job under that filter.
      if (route.statuses.length > 0 && data.last_runs === undefined) {
        throw new ReadFailure(
          undefined,
          'This daemon is older than API 0.117 and ignores the Status filter',
        )
      }
      const lastRuns = data.last_runs ?? {}
      jobs = data.jobs.map((job) => ({ job, last: lastRuns[job.uid] }))
      historyUnavailable = data.last_runs === undefined
      fleetProjects = data.projects
    } else if (route.tab === 'runs') {
      const result = await listAllCronRuns(runParams(), { signal })
      if (result.status !== 200) failRead(result)
      if (current !== generation) return
      runs = result.data.runs
      fleetProjects = result.data.projects
      nextBeforeUID = result.data.next_before_uid
    } else {
      const targets =
        projectIDs.length > 0
          ? projects.filter((project) => projectIDs.includes(project.id))
          : projects
      // At most 6 in flight. Browsers already cap HTTP/1.1 connections per host;
      // this bounds the burst of reads the daemon (or a proxied remote daemon)
      // receives, and applies over HTTP/2, where the browser sets no per-host cap.
      const settled = await settleLimited(targets, 6, (project) =>
        listCronWorkflows({ projectId: project.id }, undefined, { signal }),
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
      loadingMore = false
      partial = false
      held = false
      historyUnavailable = false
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
      if (result.status !== 200) failRead(result)
      if (current !== generation) return
      runs = [...runs, ...result.data.runs]
      nextBeforeUID = result.data.next_before_uid
      const known = new Set(fleetProjects.map((project) => project.id))
      fleetProjects = [
        ...fleetProjects,
        ...result.data.projects.filter((project) => !known.has(project.id)),
      ]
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
      projectUID: route.projectUID,
      statuses: tab === 'workflows' ? [] : route.statuses.filter((s) => allowed.includes(s)),
    })
  }

  function changeProject(uid: string): void {
    onRoute({ ...route, projectUID: uid || undefined })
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
      projectUID: route.projectUID,
      // Status filters a job by its latest run on Jobs, but a run by itself on
      // Runs, so it does not carry over.
      statuses: [],
      jobUID: job.uid,
    })
  }

  function clearJob(): void {
    onRoute({ tab: route.tab, projectUID: route.projectUID, statuses: route.statuses })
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
      value={route.projectUID ?? ''}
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
      title={failure.code === undefined && !failure.unreachable && failure.message
        ? failure.message
        : `Can't load cron ${route.tab}`}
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
                  {:else if historyUnavailable}
                    <span class="muted">Run history unavailable</span>
                  {:else}
                    <span class="muted">Never ran</span>
                  {/if}
                </td>
                <td>
                  <button type="button" class="link" onclick={() => openJobRuns(job)}
                    >{job.name}</button
                  >
                  {#if !job.definition.enabled}<span class="muted gap">Paused</span>{/if}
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
  {#if partial}
    <p class="note" role="status">
      Some projects couldn't be read, so their workflows are not listed.
    </p>
  {/if}
  {#if historyUnavailable}
    <p class="note" role="status">
      This daemon does not report run history. Upgrade the daemon to API 0.117 or later to see each
      job's last run.
    </p>
  {/if}
  {#if held}
    <p class="note" role="status">
      Some workflows are held and not listed. Read them with the CLI.
    </p>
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
