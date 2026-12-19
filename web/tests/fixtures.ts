import { spawn, spawnSync, type ChildProcess } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { mkdtemp, mkdir, readFile, readdir, rm, writeFile } from 'node:fs/promises'
import { createServer } from 'node:net'
import { delimiter, dirname, join } from 'node:path'
import { tmpdir } from 'node:os'
import { DatabaseSync } from 'node:sqlite'

import { expect, test as base, type APIResponse, type Page } from '@playwright/test'

import { createDevChildEnvironment } from '../src/lib/dev-environment'
import { retryPortBind } from '../src/lib/port-bind-retry'

interface RuntimeRecord {
  metadata?: Record<string, string>
}

export interface BrowserCredentials {
  session: string
  csrf: string
}

export interface SeededIssue {
  id: number
  uid: string
  short_id: string
  qualified_id: string
  project_id: number
  project_uid: string
  title: string
  revision: number
}

export interface KataFixture {
  origin: string
  projectID: number
  projectUID: string
  launch(page: Page, route?: string): Promise<BrowserCredentials>
  loginOwner(page: Page, route: string): Promise<BrowserCredentials>
  snapshot(
    page: Page,
    credentials: BrowserCredentials,
    query?: string,
  ): Promise<Record<string, unknown>>
  request(
    page: Page,
    credentials: BrowserCredentials,
    method: string,
    path: string,
    data?: unknown,
    headers?: Record<string, string>,
  ): Promise<APIResponse>
  seedIssue(
    page: Page,
    credentials: BrowserCredentials,
    input: Record<string, unknown> & { title: string },
  ): Promise<SeededIssue>
  seedLogbook(first?: number): void
  restart(): Promise<void>
  restartReadonly(): Promise<void>
  restartIdentity(enabled?: boolean): Promise<void>
  /** Records a failing job, a job that never ran and a workflow in example-project. */
  seedCron(): Promise<void>
  prepareSyncDiagnostic(name?: string): Promise<void>
  recordSyncDiagnosticError(): void
  clearSyncDiagnosticError(): void
  runSyncDiagnostic(shell: 'bash' | 'pwsh', command: string, legacy?: boolean): string
}

interface RunningFixture {
  fixture: KataFixture
  stop(): Promise<void>
}

const daemonStderr = new WeakMap<ChildProcess, string>()

export const test = base.extend<{ kata: KataFixture; diagnosticKata: KataFixture }>({
  kata: [
    async ({ browserName, page }, use) => {
      void browserName
      const running = await startProductionFixture()
      try {
        await use(running.fixture)
      } finally {
        try {
          // Finish intercepted requests before their temporary daemon shuts down.
          await page.unrouteAll({ behavior: 'wait' })
        } finally {
          await running.stop()
        }
      }
    },
    // Each test needs fresh tasks, projects, and daemon settings, even on the same worker.
    { scope: 'test', timeout: 120_000 },
  ],
  diagnosticKata: async ({ browserName }, use) => {
    void browserName
    const running = await startProductionFixture()
    try {
      await use(running.fixture)
    } finally {
      await running.stop()
    }
  },
})

export { expect }

export async function storedCredentials(page: Page): Promise<BrowserCredentials> {
  const credentials = await page.evaluate(() => {
    const value = sessionStorage.getItem('kata.web.session.v1')
    if (!value) return null
    const parsed = JSON.parse(value) as { session?: unknown; csrf?: unknown }
    return {
      session: typeof parsed.session === 'string' ? parsed.session : '',
      csrf: typeof parsed.csrf === 'string' ? parsed.csrf : '',
    }
  })
  if (!credentials?.session || !credentials.csrf) throw new Error('browser session was not stored')
  return credentials
}

async function startProductionFixture(): Promise<RunningFixture> {
  const binary = process.env.KATA_WEB_E2E_BINARY
  if (!binary) throw new Error('shared browser test daemon binary is unavailable')
  const root = await mkdtemp(join(tmpdir(), 'kata-web-browser-e2e-'))
  const home = join(root, 'home')
  const workspace = join(root, 'workspace')
  const remoteHome = join(root, 'remote-home')
  const remoteWorkspace = join(root, 'remote-workspace')
  await Promise.all([mkdir(home), mkdir(workspace), mkdir(remoteHome), mkdir(remoteWorkspace)])

  const environment: NodeJS.ProcessEnv = {
    ...createDevChildEnvironment(process.env, {
      home,
      workspace,
      database: join(home, 'kata.db'),
    }),
    KATA_AUTH_TOKEN: 'example-local-token',
    KATA_SERVER: '',
    HOME: home,
    USERPROFILE: home,
  }
  const remoteEnvironment = {
    ...createDevChildEnvironment(process.env, {
      home: remoteHome,
      workspace: remoteWorkspace,
      database: join(remoteHome, 'kata.db'),
    }),
    KATA_AUTH_TOKEN: 'example-remote-token',
    KATA_SERVER: '',
    HOME: remoteHome,
    USERPROFILE: remoteHome,
  }

  const remote = await retryPortBind(freePort, async (remotePort) => {
    const remoteOrigin = `http://127.0.0.1:${remotePort}`
    await writeFile(
      join(remoteHome, 'config.toml'),
      `listen = "127.0.0.1:${remotePort}"

[auth]
token = "example-remote-token"
`,
      { mode: 0o600 },
    )
    const daemon = startDaemon(binary, remoteWorkspace, remoteEnvironment)
    try {
      await waitForPing(remoteOrigin, daemon)
      return { daemon, origin: remoteOrigin }
    } catch (error) {
      await stopDaemon(daemon)
      throw error
    }
  })
  const { daemon: remoteDaemon, origin: remoteOrigin } = remote
  run(binary, ['projects', 'create', 'example-remote-project'], remoteWorkspace, remoteEnvironment)
  await writeFile(
    join(remoteWorkspace, '.kata.toml'),
    'version = 1\n\n[project]\nname = "example-remote-project"\n',
  )
  run(binary, ['create', 'Remote daemon task'], remoteWorkspace, remoteEnvironment)
  const directRemoteSnapshot = await fetch(`${remoteOrigin}/api/v1/ui/snapshot?view=all-open`, {
    headers: { Authorization: 'Bearer example-remote-token' },
  })
  if (!directRemoteSnapshot.ok) {
    throw new Error(`direct fixture remote snapshot failed: ${directRemoteSnapshot.status}`)
  }
  const local = await retryPortBind(freePort, async (port) => {
    const origin = `http://127.0.0.1:${port}`
    await writeFile(
      join(home, 'config.toml'),
      `active_daemon = "example-local"

[[daemon]]
name = "example-local"
local = true

[[daemon]]
name = "example-remote"
url = "${remoteOrigin}"
token = "example-remote-token"
allow_insecure = true

[web]
listen = "127.0.0.1:${port}"
`,
      { mode: 0o600 },
    )
    const daemon = startDaemon(binary, workspace, environment)
    try {
      await waitForPing(origin, daemon)
      return { daemon, origin }
    } catch (error) {
      await stopDaemon(daemon)
      throw error
    }
  })
  const { origin } = local
  let daemon = local.daemon
  run(binary, ['projects', 'create', 'example-project'], workspace, environment)
  run(binary, ['projects', 'create', 'example-inbox'], workspace, environment)
  await writeFile(
    join(workspace, '.kata.toml'),
    'version = 1\n\n[project]\nname = "example-project"\n',
  )

  const project = await discoverProject(origin, home, 'example-local-token')

  const fixture: KataFixture = {
    origin,
    projectID: project.id,
    projectUID: project.uid,
    seedLogbook(first = 1) {
      const database = new DatabaseSync(join(home, 'kata.db'))
      try {
        database.exec(`WITH RECURSIVE rows(n) AS (VALUES(${first}) UNION ALL SELECT n+1 FROM rows WHERE n<1001)
          INSERT INTO issues(uid, project_id, short_id, title, status, closed_reason, closed_at, author)
          SELECT printf('%026d', n), ${project.id}, printf('%04d', n), printf('Completed %04d', n),
                 'closed', 'done', strftime('%Y-%m-%dT12:00:00Z', '2023-01-01', '+' || n || ' days'), 'user-a'
          FROM rows;
          INSERT INTO issues(uid, project_id, short_id, title, status, closed_reason, closed_at, author)
          SELECT '0000000000000000000000ABCD', id, 'abcd', 'Other project close',
                 'closed', 'done', '2026-01-01T12:00:00Z', 'user-a'
          FROM projects WHERE name='example-inbox';
          UPDATE issues SET closed_at=(SELECT closed_at FROM issues WHERE short_id='0902')
            WHERE short_id='0901' AND project_id=${project.id};
          INSERT INTO links(from_issue_id,to_issue_id,from_issue_uid,to_issue_uid,type,author)
            SELECT c.id,p.id,c.uid,p.uid,'parent','user-a' FROM issues c, issues p
            WHERE c.short_id='0901' AND p.short_id='0902' AND c.project_id=${project.id} AND p.project_id=${project.id}`)
      } finally {
        database.close()
      }
    },
    async seedCron() {
      const write = async (name: string, body: unknown): Promise<string> => {
        const path = join(root, name)
        await writeFile(path, JSON.stringify(body))
        return path
      }
      const definition = (title: string) => ({
        version: 1,
        kind: 'job',
        enabled: true,
        trigger: { kind: 'cron', cron: '0 9 * * *', timezone: 'UTC' },
        action: { kind: 'execute', prompt: 'Check the example project.' },
        issue: { kind: 'per-run', title },
        overlap: 'forbid',
        catchup: 'latest',
        checkout_key: 'example-project',
        options: { adapter: 'example-adapter' },
      })
      const createJob = async (name: string) => {
        const file = await write('cron-job.json', { name, definition: definition(name) })
        const out = run(
          binary,
          ['cron', 'job', 'create', '--file', file, '--json'],
          workspace,
          environment,
        )
        const { job } = JSON.parse(out) as { job: { uid: string; definition_event_uid: string } }
        return job
      }
      const failing = await createJob('Nightly check')
      await createJob('Weekly digest')
      const observation = await write('cron-observation.json', {
        job_uid: failing.uid,
        definition_event_uid: failing.definition_event_uid,
        occurrence_key: 'daily:2026-12-18',
        executor_label: 'example-runner',
        status: 'failed',
        started_at: '2026-12-18T09:00:00Z',
        ended_at: '2026-12-18T09:01:00Z',
        summary: {
          version: 1,
          message: 'reason: check_failed\nThe example check exited with status 2.',
        },
        expected_revision: 0,
      })
      run(
        binary,
        [
          'cron',
          'run',
          'observe',
          '01J00000000000000000000R01',
          '--json-input',
          observation,
          '--json',
        ],
        workspace,
        environment,
      )
      const workflow = await write('cron-workflow.json', {
        name: 'Release checks',
        definition: {
          version: 1,
          steps: [
            { key: 'check', kind: 'command', command: 'git diff --check' },
            { key: 'test', kind: 'command', command: 'make test', after: ['check'] },
          ],
        },
      })
      run(
        binary,
        ['cron', 'workflow', 'create', '--file', workflow, '--json'],
        workspace,
        environment,
      )
    },
    async prepareSyncDiagnostic(name = `spoke \\"project"’s'\\`) {
      run(binary, ['projects', 'rename', 'example-project', name], workspace, environment)
    },
    recordSyncDiagnosticError() {
      const database = new DatabaseSync(join(home, 'kata.db'))
      try {
        // A spoke awaiting leave can retain its last error while transport is disabled.
        database
          .prepare(
            `UPDATE federation_bindings SET role='spoke', enabled=0, hub_url='http://127.0.0.1:9', hub_project_id=42, bound_actor='example-owner' WHERE project_id=?`,
          )
          .run(project.id)
        database
          .prepare(
            `INSERT INTO federation_sync_status(project_id, last_error_at, last_error)
          SELECT id, '2026-10-01T12:00:00Z', 'example sync failure' FROM projects WHERE id = ?
          ON CONFLICT(project_id) DO UPDATE SET last_error_at=excluded.last_error_at, last_error=excluded.last_error`,
          )
          .run(project.id)
        database
          .prepare(
            `INSERT INTO federation_quarantine(project_id, direction, first_event_id, last_event_id, event_uids, error)
          SELECT id, 'push', 1, 1, '["example-event"]', 'example held-back batch failure' FROM projects WHERE id = ?`,
          )
          .run(project.id)
      } finally {
        database.close()
      }
    },
    clearSyncDiagnosticError() {
      const database = new DatabaseSync(join(home, 'kata.db'))
      try {
        database
          .prepare('UPDATE federation_sync_status SET last_error = NULL, last_error_at = NULL')
          .run()
      } finally {
        database.close()
      }
    },
    runSyncDiagnostic(shell, command, legacy = false) {
      const result = spawnSync(
        shell,
        shell === 'bash'
          ? ['-c', command]
          : [
              '-NoProfile',
              '-NonInteractive',
              '-Command',
              legacy ? `$PSNativeCommandArgumentPassing='Legacy'; ${command}` : command,
            ],
        {
          cwd: workspace,
          env: {
            ...environment,
            PATH: `${dirname(binary)}${delimiter}${environment.PATH ?? environment.Path ?? ''}`,
          },
          encoding: 'utf8',
        },
      )
      if (result.status !== 0)
        throw new Error(`${shell} diagnostic failed: ${result.error?.message ?? result.stderr}`)
      return result.stdout
    },
    async launch(page, route = '/kata?view=all-open') {
      await page.goto(`${origin}${route}`)
      await expect(page.getByRole('region', { name: 'Kata workspace' })).toBeVisible()
      return storedCredentials(page)
    },
    async loginOwner(page, route) {
      const login = await page.request.post(`${origin}/api/v1/ui/session/login`, {
        headers: { Origin: origin },
        data: { token: 'example-local-token', return_path: route },
      })
      expect(login.ok()).toBe(true)
      const credentials = (await login.json()) as BrowserCredentials
      await page.evaluate((value) => {
        sessionStorage.setItem(
          'kata.web.session.v1',
          JSON.stringify({ session: value.session, csrf: value.csrf }),
        )
      }, credentials)
      await page.goto(`${origin}${route}`)
      return credentials
    },
    async snapshot(page, credentials, query = 'view=all-open') {
      const response = await fixture.request(
        page,
        credentials,
        'GET',
        `/api/v1/ui/snapshot?${query}`,
      )
      expect(response.ok()).toBe(true)
      return (await response.json()) as Record<string, unknown>
    },
    async request(page, credentials, method, path, data, headers = {}) {
      return page.request.fetch(`${origin}${path}`, {
        method,
        headers: {
          Origin: origin,
          'X-Kata-Web-Session': credentials.session,
          ...(method === 'GET' || method === 'HEAD' ? {} : { 'X-Kata-CSRF': credentials.csrf }),
          ...headers,
        },
        ...(data === undefined ? {} : { data }),
      })
    },
    async seedIssue(page, credentials, input) {
      const response = await fixture.request(
        page,
        credentials,
        'POST',
        `/api/v1/projects/${project.id}/issues`,
        { actor: 'user-a', force_new: true, ...input },
        { 'Idempotency-Key': randomUUID() },
      )
      if (!response.ok()) throw new Error(`issue seed failed with status ${response.status()}`)
      return ((await response.json()) as { issue: SeededIssue }).issue
    },
    async restart() {
      await stopDaemon(daemon)
      daemon = startDaemon(binary, workspace, environment)
      await waitForPing(origin, daemon)
    },
    async restartIdentity(enabled = true) {
      await stopDaemon(daemon)
      const configPath = join(home, 'config.toml')
      const original = (await readFile(configPath, 'utf8')).replace(
        /\n\[auth\]\nrequire_token_identity = true\n$/,
        '',
      )
      await writeFile(
        configPath,
        original + (enabled ? '\n[auth]\nrequire_token_identity = true\n' : ''),
        { mode: 0o600 },
      )
      daemon = startDaemon(binary, workspace, environment)
      await waitForPing(origin, daemon)
    },
    async restartReadonly() {
      await stopDaemon(daemon)
      daemon = startDaemon(binary, workspace, environment, ['--insecure-readonly'])
      await waitForPing(origin, daemon)
    },
  }

  return {
    fixture,
    async stop() {
      await Promise.all([stopDaemon(daemon), stopDaemon(remoteDaemon)])
      await rm(root, { recursive: true, force: true })
    },
  }
}

function run(command: string, args: string[], cwd: string, env: NodeJS.ProcessEnv): string {
  const result = spawnSync(command, args, { cwd, env, encoding: 'utf8' })
  if (result.status !== 0) {
    throw new Error(`${command} failed with status ${result.status}: ${result.stderr}`)
  }
  return result.stdout
}

function startDaemon(
  binary: string,
  cwd: string,
  env: NodeJS.ProcessEnv,
  extraArgs: string[] = [],
): ChildProcess {
  const daemon = spawn(binary, ['daemon', 'start', '--foreground', ...extraArgs], {
    cwd,
    env,
    stdio: ['ignore', 'ignore', 'pipe'],
  })
  daemonStderr.set(daemon, '')
  daemon.stderr?.on('data', (chunk: Buffer | string) => {
    const output = `${daemonStderr.get(daemon) ?? ''}${String(chunk)}`
    daemonStderr.set(daemon, output.slice(-8192))
  })
  return daemon
}

async function stopDaemon(daemon: ChildProcess): Promise<void> {
  if (daemon.exitCode !== null) return
  daemon.kill('SIGTERM')
  await Promise.race([
    new Promise<void>((resolve) => daemon.once('exit', () => resolve())),
    new Promise<void>((resolve) => setTimeout(resolve, 5_000)),
  ])
  if (daemon.exitCode === null) daemon.kill('SIGKILL')
}

async function waitForPing(origin: string, daemon: ChildProcess): Promise<void> {
  const deadline = Date.now() + 15_000
  while (Date.now() < deadline) {
    if (daemon.exitCode !== null) {
      const stderr = daemonStderr.get(daemon)?.trim()
      throw new Error(
        `Kata daemon exited with status ${daemon.exitCode}${stderr ? `: ${stderr}` : ''}`,
      )
    }
    try {
      if ((await fetch(`${origin}/api/v1/ping`)).ok) return
    } catch {
      // Listener startup is still in progress.
    }
    await new Promise((resolve) => setTimeout(resolve, 50))
  }
  throw new Error('Kata browser listener did not become ready')
}

async function waitForRuntime(home: string, origin: string): Promise<string> {
  const deadline = Date.now() + 10_000
  while (Date.now() < deadline) {
    for (const path of await runtimeRecords(home)) {
      try {
        const record = JSON.parse(await readFile(path, 'utf8')) as RuntimeRecord
        if (record.metadata?.web_origin === origin) return path
      } catch {
        // Runtime publication may still be in progress.
      }
    }
    await new Promise((resolve) => setTimeout(resolve, 50))
  }
  throw new Error('Kata browser runtime record did not become ready')
}

async function runtimeRecords(root: string): Promise<string[]> {
  const found: string[] = []
  const visit = async (directory: string): Promise<void> => {
    let entries
    try {
      entries = await readdir(directory, { withFileTypes: true })
    } catch {
      return
    }
    for (const entry of entries) {
      const path = join(directory, entry.name)
      if (entry.isDirectory()) await visit(path)
      else if (/^daemon\.\d+\.json$/.test(entry.name)) found.push(path)
    }
  }
  await visit(root)
  return found
}

async function discoverProject(
  origin: string,
  home: string,
  token: string,
): Promise<{ id: number; uid: string }> {
  await waitForRuntime(home, origin)
  const sessionResponse = await fetch(`${origin}/api/v1/ui/session/login`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Origin: origin },
    body: JSON.stringify({ token, return_path: '/kata?view=all-open' }),
  })
  const cookie = sessionResponse.headers.get('set-cookie')?.split(';', 1)[0]
  const credentials = (await sessionResponse.json()) as { session: string; csrf: string }
  const snapshot = await fetch(`${origin}/api/v1/ui/snapshot?view=all-open`, {
    headers: { Cookie: cookie ?? '', 'X-Kata-Web-Session': credentials.session },
  })
  const body = (await snapshot.json()) as {
    catalog: Array<{ project: { id: number; uid: string; name: string } }>
  }
  const project = body.catalog.find(({ project }) => project.name === 'example-project')?.project
  if (!project) throw new Error('neutral project was not visible in the production snapshot')
  const inbox = body.catalog.find(({ project }) => project.name === 'example-inbox')?.project
  if (!inbox) throw new Error('neutral Inbox project was not visible in the production snapshot')
  const metadata = await fetch(`${origin}/api/v1/projects/${inbox.id}/metadata`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      Cookie: cookie ?? '',
      Origin: origin,
      'X-Kata-Web-Session': credentials.session,
      'X-Kata-CSRF': credentials.csrf,
    },
    body: JSON.stringify({ actor: 'user-a', patch: { role: 'inbox' } }),
  })
  if (!metadata.ok) throw new Error(`failed to designate fixture Inbox: ${metadata.status}`)
  const roster = await fetch(`${origin}/api/v1/ui/daemons`, {
    headers: { Cookie: cookie ?? '', 'X-Kata-Web-Session': credentials.session },
  })
  if (!roster.ok) throw new Error(`failed to load fixture daemon roster: ${roster.status}`)
  const daemonBody = (await roster.json()) as { daemons?: Array<{ id?: string }> }
  if (!daemonBody.daemons?.some((daemon) => daemon.id === 'example-remote')) {
    throw new Error('fixture remote daemon was not present in the browser roster')
  }
  const remoteSnapshot = await fetch(`${origin}/api/v1/ui/proxy/api/v1/ui/snapshot?view=all-open`, {
    headers: {
      Cookie: cookie ?? '',
      'X-Kata-Web-Session': credentials.session,
      'X-Kata-Web-Daemon': 'example-remote',
    },
  })
  if (!remoteSnapshot.ok) {
    const failure = (await remoteSnapshot.json()) as { error?: { code?: string } }
    throw new Error(
      `fixture remote snapshot failed with status ${remoteSnapshot.status}: ${failure.error?.code ?? 'unknown'}`,
    )
  }
  return project
}

async function freePort(): Promise<number> {
  return new Promise((resolvePort, reject) => {
    const server = createServer()
    server.once('error', reject)
    server.listen(0, '127.0.0.1', () => {
      const address = server.address()
      if (!address || typeof address === 'string') {
        server.close(() => reject(new Error('failed to allocate browser port')))
        return
      }
      server.close(() => resolvePort(address.port))
    })
  })
}
