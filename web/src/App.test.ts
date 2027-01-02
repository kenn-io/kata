// @vitest-environment-options { "url": "http://127.0.0.2/kata" }

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import { tick } from 'svelte'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

vi.mock('./lib/kata/projection', async (importOriginal) => {
  const original = await importOriginal<typeof import('./lib/kata/projection')>()
  return { ...original, normalizeKataUISnapshot: vi.fn(original.normalizeKataUISnapshot) }
})

// The notice posts once on load. These tests count the requests of the app itself.
const promoNotice = vi.hoisted(() => vi.fn())
vi.mock('./components/PromoNotice.svelte', () => ({ default: promoNotice }))

import App from './App.svelte'
import { TaskDrafts } from './lib/kata/taskDrafts'
import { normalizeKataUISnapshot } from './lib/kata/projection'
import { preferencesStorageKey } from './lib/state/preferences'
import { isRecord, jsonRecord, requestJSON, requestURL } from './test/fetch'
import { reference } from './test/reference'

// The app sidebar's footer is also a navigation named Settings; the categories are the one `SettingsLayout` renders.
function settingsCategories() {
  const nav = screen
    .getAllByRole('navigation', { name: 'Settings' })
    .find((element) => element.classList.contains('kit-settings__nav'))
  if (!nav) throw new Error('Settings categories are not shown')
  return within(nav)
}

async function settingsCategory(name: string) {
  return waitFor(() => settingsCategories().getByRole('button', { name }))
}

describe('App', () => {
  beforeEach(() => {
    localStorage.clear()
    document.documentElement.classList.remove('dark')
    history.replaceState(null, '', '/kata')
    // Browsers omit randomUUID on plain HTTP origins other than loopback.
    Object.defineProperty(crypto, 'randomUUID', { value: undefined, configurable: true })
  })

  afterEach(() => {
    cleanup()
    Reflect.deleteProperty(crypto, 'randomUUID')
    document.documentElement.classList.remove('dark')
    vi.unstubAllGlobals()
    vi.useRealTimers()
    vi.restoreAllMocks()
  })

  function openingLists() {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const page = Promise.withResolvers<Response>()
    const full = Promise.withResolvers<Response>()
    const pageAborted = vi.fn()
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = requestOf(input, init)
      const url = new URL(request.url)
      if (url.pathname.endsWith('/daemons')) return Response.json(daemonRoster())
      if (url.pathname.endsWith('/telemetry')) return telemetryAccepted()
      if (!url.pathname.endsWith('/snapshot')) return Response.json({})
      if (url.searchParams.get('limit') !== '200') return full.promise
      request.signal.addEventListener('abort', pageAborted)
      return page.promise
    })
    render(App)
    return { page, full, pageAborted }
  }

  it('keeps editing disabled while the newest tasks are loading', async () => {
    const { page, full } = openingLists()
    page.resolve(Response.json(snapshot()))
    await screen.findByText('Loading…')
    expect(screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled')).toBe(
      'true',
    )
    full.resolve(Response.json(snapshot()))
    await screen.findByText('1 task')
  })

  it('offers Retry when the full list fails after the newest tasks appear', async () => {
    const { page, full } = openingLists()
    page.resolve(Response.json(snapshot()))
    await screen.findByText('Example issue')
    full.resolve(new Response('', { status: 400 }))
    await screen.findByRole('button', { name: 'Retry' })
    expect(screen.getByRole('alert').textContent).toContain("Couldn't load workspace")
    expect(screen.queryByText('Example issue')).toBeNull()
  })

  it('cancels the opening page and ignores a late response after the full list arrives', async () => {
    const { page, full, pageAborted } = openingLists()
    full.resolve(Response.json(snapshot()))
    await screen.findByText('1 task')
    expect(pageAborted).toHaveBeenCalledOnce()
    page.resolve(Response.json(snapshot()))
    await new Promise((resolve) => setTimeout(resolve, 0))
    expect(screen.getByText('1 task')).toBeTruthy()
  })

  it.each([
    'scope=01J00000000000000000000002',
    'issue=01J00000000000000000000001',
    'owner=user-a',
    'text=example',
    'layout=board',
    'view=scheduled',
    'a saved title sort',
  ])('loads the entire list directly for %s', async (query) => {
    if (query === 'a saved title sort') {
      localStorage.setItem('kata:issue-sort/v1', JSON.stringify({ key: 'title', direction: 'asc' }))
    } else {
      history.replaceState(null, '', '/kata?' + query)
    }
    const requests = stubShortLink(shortLinkResolved)
    render(App)
    await waitFor(() => expect(requests).toHaveLength(1))
    expect(requests[0]!.searchParams.has('limit')).toBe(false)
  })

  it.each(['project', 'task', 'history'])('handles early %s navigation', async (target) => {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    const data = snapshot()
    if (target === 'task') data.capabilities.updates = 'sse'
    const project = data.catalog[0]!
    data.catalog.push({
      ...project,
      project: {
        ...project.project,
        id: 8,
        uid: '01J00000000000000000000003',
        name: 'other-project',
      },
    })
    const requests: Request[] = []
    const full = Promise.withResolvers<Response>()
    const stream = vi.fn()
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = requestOf(input, init)
      const url = new URL(request.url)
      if (url.pathname.endsWith('/daemons')) return Response.json(daemonRoster())
      if (url.pathname.endsWith('/telemetry')) return telemetryAccepted()
      if (url.pathname.endsWith('/events/stream')) stream()
      if (!url.pathname.endsWith('/snapshot')) return Response.json({})
      requests.push(request)
      if (url.searchParams.get('limit') === '200') return Response.json(data)
      return full.promise
    })
    render(App)
    const row = await screen.findByRole('button', { name: /Example issue/ })
    if (target === 'history') {
      history.replaceState(null, '', '/kata?view=all-open')
      await fireEvent(window, new PopStateEvent('popstate'))
    } else {
      await fireEvent.click(
        target === 'task' ? row : screen.getByRole('button', { name: /other-project 1/ }),
      )
    }
    expect(screen.queryByText('0 tasks')).toBeNull()
    expect(screen.getByText('Loading…')).toBeTruthy()
    expect(row.isConnected).toBe(true)
    expect(stream).not.toHaveBeenCalled()
    if (target === 'task') {
      await waitFor(() => expect(requests).toHaveLength(3))
      expect(requests[1]!.signal.aborted).toBe(true)
      expect(new URL(requests[2]!.url).searchParams.has('selected_issue_uid')).toBe(true)
      return
    }
    expect(requests).toHaveLength(2)
    expect(requests[1]!.signal.aborted).toBe(false)
    full.resolve(Response.json(data))
    await screen.findByRole('heading', {
      name: target === 'history' ? 'All open' : 'other-project',
    })
  })

  it('takes further edits, with the new revision, while the task list is still reloading', async () => {
    const server = stubTaskEdits()
    render(App)
    await setPriority('P2', 'P1')
    await addLabel('urgent')
    await pickScheduledDay(/January 22, 2027/)
    await pickScheduledDay(/January 25, 2027/)

    await waitFor(() => expect(server.writes).toHaveLength(4))
    expect(server.writes.slice(2).map((write) => write.headers.get('If-Match'))).toEqual([
      '"rev-3"',
      '"rev-4"',
    ])
    expect(Object.fromEntries(server.taskReads[0]!.searchParams)).toMatchObject({
      view: 'all-open',
      project_uid: '01J00000000000000000000002',
      selected_issue_uid: '01J00000000000000000000001',
      include_history: 'true',
      limit: '1',
    })
    server.releaseList()
  })

  it('allows another edit after Mark handled while the list is still reloading', async () => {
    const server = stubTaskEdits({ fields: { labels: ['bug', 'needs-review'] } })
    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Mark handled' }))
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Mark handled' })).toBeNull())
    await addLabel('urgent')
    await waitFor(() => expect(server.writes).toHaveLength(2))
    server.releaseList()
  })

  it.each([
    ['fails', () => new Response('', { status: 500 })],
    ['stalls', () => new Promise<Response>(() => {})],
  ])('unlocks once the list reloads when the task read %s', async (_, taskRead) => {
    const server = stubTaskEdits({ taskRead })
    render(App)
    await setPriority('P2', 'P1')

    await waitFor(() => expect(server.taskReads).toHaveLength(1))
    await new Promise((resolve) => setTimeout(resolve, 0))
    const add = screen.getByRole<HTMLButtonElement>('button', { name: 'Add label' })
    expect(add.disabled).toBe(true)
    server.releaseList()
    await waitFor(() => expect(add.disabled).toBe(false))
  })

  it('waits for the list when another task is opened before the save returns', async () => {
    let save!: () => void
    const saving = new Promise<void>((resolve) => (save = resolve))
    const server = stubTaskEdits({ write: () => saving })
    render(App)
    await setPriority('P2', 'P1')
    await fireEvent.click(screen.getByRole('button', { name: /Second issue/ }))
    await waitFor(() => expect(window.location.search).toContain('01J00000000000000000000003'))
    await new Promise((resolve) => setTimeout(resolve, 0))
    save()
    await waitFor(() => expect(server.saved()).toBe(true))
    await new Promise((resolve) => setTimeout(resolve, 0))

    expect(server.taskReads).toHaveLength(0)
    const add = screen.getByRole<HTMLButtonElement>('button', { name: 'Add label' })
    expect(add.disabled).toBe(true)
    server.releaseList()
    await waitFor(() => expect(add.disabled).toBe(false))
  })

  it.each([400, 503])('shows a late write failure (%i) once on the edited task', async (status) => {
    const reply = Promise.withResolvers<Response>()
    const server = stubTaskEdits({ write: () => reply.promise })
    render(App)
    await setPriority('P2', 'P1')
    await waitFor(() => expect(server.writes).toHaveLength(1))
    async function open(title: string) {
      await fireEvent.click(screen.getByRole('button', { name: new RegExp(title) }))
      await screen.findByRole('heading', { name: title })
    }
    await open('Second issue')
    reply.resolve(
      Response.json({ error: { code: 'validation', message: 'Priority refused' } }, { status }),
    )
    const add = await screen.findByRole<HTMLButtonElement>('button', { name: 'Add label' })
    await waitFor(() => expect(add.disabled).toBe(false))
    expect(document.querySelector('.mutation-message')).toBeNull()

    await open('Example issue')
    const message = status === 400 ? /Priority refused/ : /write result is uncertain/
    await screen.findByText(message)
    await fireEvent.click(screen.getByRole('button', { name: 'Graph' }))
    await screen.findByRole('region', { name: 'Reachable task graph' })
    expect(screen.getByText(message)).toBeTruthy()
    if (status === 400) {
      await fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }))
      expect(screen.queryByText(message)).toBeNull()
    }
    history.back()
    await waitFor(() =>
      expect(screen.queryByRole('region', { name: 'Reachable task graph' })).toBeNull(),
    )
    if (status === 503) expect(screen.getByText(message)).toBeTruthy()
    history.back()
    await screen.findByRole('heading', { name: 'Second issue' })
    expect(screen.queryByText(message)).toBeNull()
    await open('Example issue')
    expect(screen.queryByText(message)).toBeNull()
  })

  it('shows and dismisses a warning returned when moving a task into a disconnected shared project', async () => {
    const warning =
      'this task stays on this computer; shared-project cannot reconnect until you move it back. To share it, create a new task after reconnecting.'
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const data = snapshot()
    const targetProject = {
      ...data.catalog[0]!.project,
      id: 8,
      uid: '01J00000000000000000000009',
      name: 'shared-project',
    }
    data.catalog.push({
      project: targetProject,
      stats: { Open: 0, Closed: 0, LastEventAt: '2026-08-01T12:00:00.000Z' },
    })
    const task = data.collection[0]!
    history.replaceState(null, '', `/kata?view=all-open&issue=${task.uid}`)
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = requestOf(input, init)
      const url = new URL(request.url)
      if (url.pathname.endsWith('/daemons')) return Response.json(daemonRoster())
      if (url.pathname.endsWith('/telemetry')) return telemetryAccepted()
      if (url.pathname.endsWith('/move') && request.method === 'POST') {
        task.project_id = targetProject.id
        task.project_uid = targetProject.uid
        task.project_name = targetProject.name
        task.revision += 1
        data.cursor += 1
        return Response.json({
          changed: true,
          issue: task,
          issues: [task],
          new_short_id: task.short_id,
          event_id: 99,
          warnings: [warning],
        })
      }
      if (url.pathname.endsWith('/api/v1/ui/snapshot')) {
        return Response.json({
          ...data,
          selected: availableSelection(task),
        })
      }
      return Response.json({})
    })

    render(App)
    await screen.findByRole('heading', { name: 'Example issue' })
    await fireEvent.click(screen.getByRole('button', { name: 'Project: example-project' }))
    const dialog = await screen.findByRole('dialog', { name: 'Move task' })
    await fireEvent.click(within(dialog).getByRole('button', { name: /shared-project/ }))

    const notice = await screen.findByText(warning)
    const alert = notice.closest('.mutation-message')
    expect(alert).toBeTruthy()
    expect(alert?.getAttribute('data-tone')).toBe('warning')
    expect(alert?.getAttribute('role')).toBe('status')
    await fireEvent.click(within(alert as HTMLElement).getByRole('button', { name: 'Dismiss' }))
    expect(screen.queryByText(warning)).toBeNull()
  })

  it('consumes a late attachment failure after switching tasks', async () => {
    const reply = Promise.withResolvers<Response>()
    const server = stubTaskEdits({ write: () => reply.promise })
    Object.assign(server.capabilities, { attachments: true })
    const view = render(App)
    await screen.findByRole('button', { name: 'Attach files' })
    await fireEvent.change(view.container.querySelector('input[type="file"]')!, {
      target: { files: [new File(['image'], 'screen.png', { type: 'image/png' })] },
    })
    await waitFor(() => expect(server.writes).toHaveLength(1))
    await fireEvent.click(screen.getByRole('button', { name: /Second issue/ }))
    await screen.findByRole('heading', { name: 'Second issue' })
    reply.resolve(Response.json({ error: { code: 'docbank_not_configured' } }, { status: 503 }))
    await waitFor(() =>
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Edit title' }).disabled).toBe(
        false,
      ),
    )
    await fireEvent.click(screen.getByRole('button', { name: /Example issue/ }))
    await screen.findByRole('heading', { name: 'Example issue' })
    await fireEvent.click(screen.getByRole('button', { name: 'Graph' }))
    await screen.findByRole('region', { name: 'Reachable task graph' })
    expect(screen.queryByText(/write result is uncertain/)).toBeNull()
  })

  it('keeps board cards still until a list that holds the edit arrives', async () => {
    const server = stubTaskEdits({
      path: '/kata?scope=01J00000000000000000000002&layout=board&issue=01J00000000000000000000001',
      fields: { owner: 'agent-a', labels: ['needs-review'] },
    })
    render(App)
    await setPriority('P2', 'P1')
    await waitFor(() => expect(server.taskReads).toHaveLength(1))
    await new Promise((resolve) => setTimeout(resolve, 0))
    // A focus refresh replaces the reload that began with the save.
    window.dispatchEvent(new Event('focus'))
    await new Promise((resolve) => setTimeout(resolve, 0))
    await fireEvent.click(screen.getByRole('button', { name: 'Close' }))

    const actions = await screen.findByRole<HTMLButtonElement>('button', {
      name: 'Actions for Example issue',
    })
    expect(actions.disabled).toBe(true)
    server.releaseList()
    await waitFor(() => expect(actions.disabled).toBe(false))
  })

  it('drops an open description draft when a refresh reports another account', async () => {
    history.replaceState(null, '', '/kata?issue=01J00000000000000000000001')
    const data = snapshot()
    let account = 'ada'
    stubShortLink(shortLinkResolved, daemonRoster(), data)
    const respond = vi.mocked(fetch).getMockImplementation()!
    vi.mocked(fetch).mockImplementation((input, init) => {
      Object.assign(data.capabilities, { account })
      return respond(input, init)
    })
    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit description' }))
    await fireEvent.input(screen.getByRole('textbox', { name: 'Edit description' }), {
      target: { value: 'Half typed' },
    })

    account = 'grace'
    window.dispatchEvent(new Event('pagehide'))
    window.dispatchEvent(new Event('focus'))

    await waitFor(() =>
      expect(screen.queryByRole('textbox', { name: 'Edit description' })).toBeNull(),
    )
    expect(screen.getByRole('button', { name: 'Edit description' })).not.toBeNull()
  })

  const typedForms = {
    description: { open: 'Edit description', field: 'Edit description' },
    title: { open: 'Edit title', field: 'Edit title' },
    'completion note': { open: 'Complete…', field: /Completion note/ },
    'new task': { open: 'New task', field: 'Quick capture' },
  }

  it.each(
    (Object.keys(typedForms) as (keyof typeof typedForms)[]).flatMap((form) =>
      (['login', 'proxy'] as const).flatMap((method) => [
        { form, method, account: 'grace', kept: undefined },
        { form, method, account: 'ada', kept: 'Half typed' },
      ]),
    ),
  )(
    'returns a typed $form after a $method sign-in only to its account ($account: $kept)',
    async ({ form, method, account, kept }) => {
      const { open, field } = typedForms[form]
      history.replaceState(null, '', '/kata?issue=01J00000000000000000000001')
      const data = snapshot()
      Object.assign(data.capabilities, { account: 'ada' })
      const roster = daemonRoster()
      Object.assign(roster.daemons[0]!, { local: true })
      stubShortLink(shortLinkResolved, roster, data)
      const respond = vi.mocked(fetch).getMockImplementation()!
      let expired = false
      let signedInAgain = false
      let release!: () => void
      const held = new Promise<void>((resolve) => (release = resolve))
      vi.mocked(fetch).mockImplementation(async (input, init) => {
        const { pathname } = new URL(requestOf(input, init).url)
        if (pathname === `/api/v1/ui/session/${method}`) {
          Object.assign(data.capabilities, { account })
          expired = false
          signedInAgain = true
          return Response.json({
            session: 'new-session',
            csrf: 'new-csrf',
            return_path: '/kata?issue=01J00000000000000000000001',
            writable: true,
            updates: 'poll',
            actor_policy: 'identity',
          })
        }
        if (pathname.endsWith('/api/v1/ui/snapshot')) {
          if (expired)
            return new Response('', {
              status: 401,
              headers: { 'X-Kata-Web-Authentication': method },
            })
          if (signedInAgain) await held
        }
        return respond(input, init)
      })
      render(App)
      await fireEvent.click((await screen.findAllByRole('button', { name: open }))[0]!)
      await fireEvent.input(await screen.findByRole('textbox', { name: field }), {
        target: { value: 'Half typed' },
      })

      expired = true
      window.dispatchEvent(new Event('pagehide'))
      window.dispatchEvent(new Event('focus'))
      if (method === 'login') {
        await fireEvent.input(await screen.findByLabelText('Token'), {
          target: { value: 'example-token' },
        })
        await fireEvent.click(screen.getByRole('button', { name: 'Log in' }))
        await waitFor(() => expect(screen.queryByRole('form', { name: 'Log in' })).toBeNull())
      } else {
        await waitFor(() => expect(signedInAgain).toBe(true))
      }

      await waitFor(() =>
        expect(screen.queryByRole('region', { name: 'Kata workspace' })).toBeNull(),
      )
      expect(screen.queryByRole('textbox', { name: field })).toBeNull()

      release()
      expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
      expect(screen.queryByRole<HTMLInputElement>('textbox', { name: field })?.value).toBe(kept)
    },
  )

  it('adds a kept subtask under its task after signing in with an unrestricted token', async () => {
    const issueUID = '01J00000000000000000000001'
    const projectUID = '01J00000000000000000000002'
    history.replaceState(null, '', `/kata?issue=${issueUID}`)
    const data = snapshot()
    const unrestricted = { ...data.capabilities, account: 'ada' }
    Object.assign(data.capabilities, unrestricted, {
      scope: { kind: 'issue_subtree', project_uid: projectUID, root_issue_uid: issueUID },
      allowed_actions: ['issue.read', 'issue.create_child'],
      actor_policy: 'token',
      token_audit_read: false,
      expires_at: '2099-01-01T00:00:00Z',
      close_requires_evidence: true,
    })
    const roster = daemonRoster()
    Object.assign(roster.daemons[0]!, { local: true })
    stubShortLink(shortLinkResolved, roster, data)
    const respond = vi.mocked(fetch).getMockImplementation()!
    let expired = false
    let created: unknown
    vi.mocked(fetch).mockImplementation(async (input, init) => {
      const request = requestOf(input, init)
      const { pathname } = new URL(request.url)
      if (pathname === '/api/v1/ui/session/login') {
        data.capabilities = unrestricted
        expired = false
        return Response.json({
          session: 'new-session',
          csrf: 'new-csrf',
          return_path: `/kata?issue=${issueUID}`,
          writable: true,
          updates: 'poll',
          actor_policy: 'identity',
        })
      }
      if (expired && pathname.endsWith('/api/v1/ui/snapshot'))
        return new Response('', {
          status: 401,
          headers: { 'X-Kata-Web-Authentication': 'login' },
        })
      if (request.method === 'POST' && pathname.endsWith('/projects/7/issues')) {
        created = await request.json()
        return Response.json({ issue: data.collection[0], changed: true })
      }
      return respond(input, init)
    })
    render(App)
    await waitFor(() =>
      expect(
        screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled'),
      ).toBeNull(),
    )
    await fireEvent.click(screen.getByRole('button', { name: 'New task' }))
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Half typed' },
    })

    expired = true
    window.dispatchEvent(new Event('pagehide'))
    window.dispatchEvent(new Event('focus'))
    await fireEvent.input(await screen.findByLabelText('Token'), {
      target: { value: 'example-token' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Log in' }))

    const dialog = await screen.findByRole('dialog', { name: 'New task' })
    const picker = within(dialog).queryByRole('button', { name: /^Project/ })
    const add = within(dialog).getByRole<HTMLButtonElement>('button', { name: 'Add' })
    await waitFor(() => expect(add.disabled).toBe(false))
    await fireEvent.click(add)

    await waitFor(() => expect(created).toBeDefined())
    expect(created).toMatchObject({
      title: 'Half typed',
      links: [{ type: 'parent', to_ref: issueUID, to_project_uid: projectUID }],
    })
    expect(picker).toBeNull()
  })

  it.each([
    { refresh: 'succeeds', status: 200 },
    { refresh: 'fails', status: 503 },
  ])('keeps the note on an already closed task when the refresh $refresh', async ({ status }) => {
    history.replaceState(null, '', '/kata?issue=01J00000000000000000000001')
    const data = snapshot()
    stubShortLink(shortLinkResolved, daemonRoster(), data)
    const respond = vi.mocked(fetch).getMockImplementation()!
    let closes = 0
    vi.mocked(fetch).mockImplementation((input, init) => {
      const { pathname } = new URL(requestOf(input, init).url)
      if (closes > 0 && status !== 200 && pathname.endsWith('/api/v1/ui/snapshot'))
        return Promise.resolve(new Response('', { status }))
      if (!pathname.endsWith('/actions/close')) return respond(input, init)
      closes += 1
      const issue = data.collection[0]!
      issue.status = 'closed'
      // How the daemon answers a repeat close: success, with nothing saved.
      return Promise.resolve(Response.json({ issue, changed: false }))
    })
    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.input(within(dialog).getByRole('textbox', { name: 'Evidence value' }), {
      target: { value: 'make test' },
    })
    const note = within(dialog).getByRole<HTMLTextAreaElement>('textbox', {
      name: /Completion note/,
    })
    const typed = 'Published, but finance still needs to hear about the price change.'
    await fireEvent.input(note, { target: { value: typed } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    const alert = await within(dialog).findByRole('alert')
    expect(alert.textContent).toContain('already completed')
    expect(alert.textContent).toContain('Copy your note')
    expect(screen.queryByText(/already_closed/)).toBeNull()
    const complete = await within(dialog).findByRole<HTMLButtonElement>('button', {
      name: 'Complete',
    })
    expect(complete.disabled).toBe(true)
    expect(note.value).toBe(typed)
    expect(closes).toBe(1)
  })

  it("shows a kept target task's title after a reload", async () => {
    history.replaceState(null, '', '/kata?issue=01J00000000000000000000001')
    stubShortLink(
      () =>
        Response.json({
          issue: {
            uid: '01J0000000000000000000BBBB',
            project_uid: '01J00000000000000000000002',
          },
        }),
      daemonRoster(),
      snapshot(),
      () => Response.json({ issues: [reference('demo', 'bbbb', 'Login fails on retry')] }),
    )
    const first = render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.click(within(dialog).getByRole('radio', { name: /Duplicate/ }))
    await fireEvent.click(within(dialog).getByRole('button', { name: /^Target issue/ }))
    await fireEvent.mouseDown(
      await within(dialog).findByRole('option', { name: /Login fails on retry/ }),
    )
    const chosen = 'Target issue: demo#bbbb Login fails on retry'
    await within(dialog).findByRole('button', { name: chosen })
    first.unmount()

    render(App)
    expect(await screen.findByRole('button', { name: chosen })).not.toBeNull()
  })

  it('opens a qualified short link with one selected snapshot', async () => {
    history.replaceState(null, '', '/kata?issue=example-project%23abc4')
    let resolution: URL | undefined
    const data = snapshot()
    data.catalog.push({
      ...data.catalog[0]!,
      project: {
        ...data.catalog[0]!.project,
        id: 8,
        uid: '01J00000000000000000000003',
        name: 'other-project',
      },
    })
    data.collection.push({
      ...data.collection[0]!,
      id: 2,
      uid: '01J00000000000000000000004',
      project_id: 8,
      project_uid: '01J00000000000000000000003',
      project_name: 'other-project',
      title: 'Other issue',
    })
    const requests = stubShortLink(
      (target) => {
        resolution = target
        return shortLinkResolved()
      },
      daemonRoster(),
      data,
    )
    render(App)
    await screen.findByRole('heading', { name: 'Example issue' })
    expect(resolution!.searchParams.get('ref')).toBe('example-project#abc4')
    expect(resolution!.searchParams.has('project_id')).toBe(false)
    expect(requests).toHaveLength(1)
    expect(requests[0]!.searchParams.get('selected_issue_uid')).toBe('01J00000000000000000000001')
    expect(screen.getByRole('button', { name: /Other issue/ })).not.toBeNull()
  })

  it.each([
    {
      status: 422,
      ref: 'abc4',
      expected: () => [
        screen.getByText('Upgrade the selected daemon to open short issue links.'),
        screen.getByRole('button', { name: 'Switch Kata daemon: example-remote' }),
      ],
      search: '?issue=example-project%23abc4',
    },
    {
      status: 404,
      ref: 'missing',
      expected: () => [screen.getByRole('button', { name: 'Search for example-project#missing' })],
      search: '?issue=example-project%23missing',
    },
    {
      status: 0,
      ref: 'abc4',
      expected: () => [
        screen.getByText('Could not connect to example-remote'),
        screen.getByRole('button', { name: 'Switch Kata daemon: example-local' }),
      ],
      search: '',
    },
  ])(
    'handles saved short link failure $status when switching daemons',
    async ({ status, ref, expected, search }) => {
      localStorage.setItem(
        'kata.web.workspace-state.v1',
        JSON.stringify({
          version: 1,
          daemons: { 'example-remote': `/kata?issue=example-project%23${ref}` },
        }),
      )
      const roster = daemonRoster()
      roster.daemons.push({
        id: 'example-remote',
        url: 'https://daemon.example',
        default: false,
        auth: 'token',
        health: 'connected',
      })
      stubShortLink(() => {
        if (!status) throw new TypeError('connection failed')
        return Response.json({}, { status })
      }, roster)
      render(App)
      await fireEvent.click(
        await screen.findByRole('button', { name: 'Switch Kata daemon: example-local' }),
      )
      await fireEvent.click(screen.getByRole('menuitemradio', { name: /example-remote/ }))
      await waitFor(() => {
        for (const element of expected()) expect(element).not.toBeNull()
        expect(location.search).toBe(search)
      })
      expect(sessionStorage.getItem('kata.web.daemon.v1')).toBe(status ? 'example-remote' : '')
      if (!status) {
        const strip = await screen.findByRole('status', { name: 'Active connection' })
        await waitFor(() => expect(strip.textContent).toContain('Connection unavailable'))
        await fireEvent.click(within(strip).getByRole('button', { name: 'Retry' }))
        await waitFor(() =>
          expect(screen.queryByRole('status', { name: 'Active connection' })).toBeNull(),
        )
      }
    },
  )

  it('clears the stale workspace connection strip on Retry', async () => {
    let healthy = true
    vi.useFakeTimers()
    history.replaceState(null, '', '/kata?view=all-open#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    let snapshotReads = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const target = new URL(requestURL(input), window.location.origin)
        if (target.pathname !== '/api/v1/ui/snapshot') return Response.json({})
        if (target.searchParams.get('limit') === '200') return emptyPage()
        snapshotReads++
        if (!healthy) return new Response('', { status: 503 })
        return Response.json(snapshot(), { headers: { ETag: `"snapshot-${snapshotReads}"` } })
      }),
    )
    render(App)
    await vi.advanceTimersByTimeAsync(0)
    expect(screen.getByRole('button', { name: /Example issue/ })).not.toBeNull()
    healthy = false
    window.dispatchEvent(new Event('focus'))
    await vi.advanceTimersByTimeAsync(0)
    await tick()
    const strip = screen.getByRole('status', { name: 'Active connection' })
    expect(strip.textContent).toContain('Connection unavailable')
    healthy = true
    await fireEvent.click(within(strip).getByRole('button', { name: 'Retry' }))
    await vi.advanceTimersByTimeAsync(0)
    await tick()
    expect(screen.queryByRole('status', { name: 'Active connection' })).toBeNull()
  })

  it('retries resolving a short link after a server failure', async () => {
    history.replaceState(null, '', '/kata?scope=example-project&issue=abc4')
    const resolutions: URL[] = []
    const data = snapshot()
    data.catalog.push({
      ...data.catalog[0]!,
      project: {
        ...data.catalog[0]!.project,
        id: 8,
        uid: '01J00000000000000000000003',
        name: 'other-project',
      },
    })
    data.collection.push({
      ...data.collection[0]!,
      id: 2,
      uid: '01J00000000000000000000004',
      project_id: 8,
      project_uid: '01J00000000000000000000003',
      project_name: 'other-project',
      title: 'Other issue',
    })
    stubShortLink(
      (target) => {
        resolutions.push(target)
        return resolutions.length === 1
          ? Response.json({}, { status: 500 })
          : Response.json({
              issue: {
                uid: '01J00000000000000000000001',
                project_uid: '01J00000000000000000000002',
              },
              scope_project_uid: '01J00000000000000000000003',
            })
      },
      daemonRoster(),
      data,
    )
    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Retry' }))
    await screen.findByRole('heading', { name: 'Example issue' })
    expect(resolutions).toHaveLength(2)
    expect(resolutions[0]!.searchParams.get('project')).toBe('example-project')
    expect(screen.getByRole('button', { name: /Other issue/ })).not.toBeNull()
    expect(screen.queryByRole('button', { name: /Example issue/ })).toBeNull()
  })

  it('discards a short link result after navigation', async () => {
    history.replaceState(null, '', '/kata?issue=example-project%23abc4')
    let finishResolution: (response: Response) => void = () => {}
    let resolving = false
    stubShortLink(() => {
      resolving = true
      return new Promise<Response>((resolve) => {
        finishResolution = resolve
      })
    })
    render(App)
    await waitFor(() => expect(resolving).toBe(true))
    history.pushState(null, '', '/kata?view=all-open')
    await fireEvent(window, new PopStateEvent('popstate'))
    finishResolution(shortLinkResolved())
    await screen.findByRole('button', { name: /Example issue/ })
    await new Promise((resolve) => setTimeout(resolve, 0))
    expect(screen.queryByRole('region', { name: 'Task detail' })).toBeNull()
  })

  it('shows a clicked project from the loaded list and keeps it current', async () => {
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    history.replaceState(null, '', '/kata?view=all-open')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const otherProjectUID = '01J00000000000000000000003'
    const initial = snapshot()
    initial.catalog.push({
      project: {
        active: true,
        id: 8,
        uid: otherProjectUID,
        name: 'other-project',
        metadata: { area: 'Personal' },
        revision: 1,
        created_at: '2026-08-01T09:00:00.000Z',
      },
      stats: { Open: 1, Closed: 0, LastEventAt: '2026-08-01T12:00:00.000Z' },
    })
    const otherIssue = (id: number, uid: string, shortID: string, title: string) => ({
      ...initial.collection[0]!,
      id,
      uid,
      project_id: 8,
      project_uid: otherProjectUID,
      project_name: 'other-project',
      short_id: shortID,
      qualified_id: `other-project#${shortID}`,
      title,
    })
    initial.collection.push(otherIssue(2, '01J00000000000000000000004', 'b2', 'Other issue'))
    const refreshed = structuredClone(initial)
    refreshed.cursor = 13
    refreshed.catalog[1]!.stats.Open = 2
    refreshed.collection.push(
      otherIssue(3, '01J00000000000000000000005', 'c3', 'Issue from another client'),
    )
    const snapshotRequests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (target.pathname.endsWith('/api/v1/ui/references')) {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname.endsWith('/api/v1/ui/snapshot')) {
          if (target.searchParams.get('limit') === '200') return emptyPage()
          snapshotRequests.push(request)
          if (snapshotRequests.length === 1) {
            return Response.json(initial, { headers: { ETag: '"snapshot-1"' } })
          }
          return Response.json(refreshed, { headers: { ETag: '"snapshot-2"' } })
        }
        return Response.json({ error: { code: 'not_found' } }, { status: 404 })
      }),
    )
    render(App)
    await screen.findByRole('button', { name: /Other issue/ })
    await waitFor(() => expect(snapshotRequests).toHaveLength(1))

    const projectButton = [
      ...document.querySelectorAll<HTMLButtonElement>('.project-select-button'),
    ].find((button) => button.textContent?.includes('other-project'))!
    await fireEvent.click(projectButton)

    expect(new URL(window.location.href).searchParams.get('scope')).toBe(otherProjectUID)
    expect(screen.getByRole('heading', { name: 'other-project' })).not.toBeNull()
    expect(screen.getByRole('button', { name: /Other issue/ })).not.toBeNull()
    expect(screen.queryByRole('button', { name: /Example issue/ })).toBeNull()
    expect(screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled')).not.toBe(
      'true',
    )
    expect(snapshotRequests).toHaveLength(1)

    await fireEvent(window, new Event('focus'))

    expect(await screen.findByRole('button', { name: /Issue from another client/ })).not.toBeNull()
    expect(screen.queryByRole('button', { name: /Example issue/ })).toBeNull()
    const refresh = new URL(snapshotRequests[1]!.url)
    expect(refresh.searchParams.get('project_uid')).toBeNull()
    expect(snapshotRequests[1]!.headers.get('If-None-Match')).toBe('"snapshot-1"')
  })

  it('keeps New task available while a clicked task loads its snapshot', async () => {
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    history.replaceState(null, '', '/kata?view=all-open')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    let snapshotReads = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const target = new URL(requestOf(input, init).url)
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (target.pathname.endsWith('/api/v1/ui/references')) {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname.endsWith('/api/v1/ui/snapshot')) {
          if (target.searchParams.get('limit') === '200') return emptyPage()
          snapshotReads += 1
          // The clicked task's snapshot stays in flight.
          if (snapshotReads > 1) return new Promise<Response>(() => {})
          return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
        }
        return Response.json({ error: { code: 'not_found' } }, { status: 404 })
      }),
    )
    render(App)
    await waitFor(() =>
      expect(
        screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled'),
      ).toBeNull(),
    )

    await fireEvent.click(screen.getByRole('button', { name: /Example issue/ }))

    expect(new URL(window.location.href).searchParams.get('issue')).toBe(
      '01J00000000000000000000001',
    )
    await waitFor(() => expect(snapshotReads).toBe(2))
    expect(
      screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled'),
    ).toBeNull()
  })

  it('blocks a task-limited New task after leaving the task for its project list', async () => {
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    const projectUID = '01J00000000000000000000002'
    const issueUID = '01J00000000000000000000001'
    history.replaceState(null, '', `/kata?view=all-open&issue=${issueUID}`)
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const scoped = {
      ...snapshot(),
      capabilities: {
        writable: true,
        updates: 'poll',
        actor_policy: 'token',
        token_audit_read: false,
        scope: { kind: 'issue_subtree', project_uid: projectUID, root_issue_uid: issueUID },
        expires_at: '2099-01-01T00:00:00Z',
        allowed_actions: ['issue.read', 'issue.create_child'],
        close_requires_evidence: true,
      },
    }
    const selected = {
      ...scoped,
      selected: {
        state: 'available',
        issue: { ...scoped.collection[0]! },
        comments: [],
        labels: [],
        links: [],
        recurrences: [],
        history: [],
      },
    }
    let snapshotReads = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const target = new URL(requestOf(input, init).url)
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (target.pathname.endsWith('/api/v1/ui/references')) {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname.endsWith('/api/v1/ui/snapshot')) {
          snapshotReads += 1
          // Later reads stay in flight, so the list keeps showing the task's snapshot.
          if (snapshotReads > 1) return new Promise<Response>(() => {})
          return Response.json(selected, { headers: { ETag: '"snapshot-1"' } })
        }
        return Response.json({ error: { code: 'not_found' } }, { status: 404 })
      }),
    )
    render(App)
    await waitFor(() =>
      expect(
        screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled'),
      ).toBeNull(),
    )

    const projectButton = [
      ...document.querySelectorAll<HTMLButtonElement>('.project-select-button'),
    ].find((button) => button.textContent?.includes('example-project'))!
    await fireEvent.click(projectButton)

    expect(new URL(window.location.href).searchParams.get('issue')).toBeNull()
    expect(
      screen
        .getByRole('button', {
          name: 'New task',
          description: 'Open a task first. This credential can only add subtasks.',
        })
        .getAttribute('aria-disabled'),
    ).toBe('true')
  })

  it('keeps the normalized collection when focus revalidation returns unchanged', async () => {
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const requests: Request[] = []
    let referencesRequested = false
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (target.pathname.endsWith('/references')) {
          referencesRequested = true
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
        requests.push(request)
        if (request.headers.get('If-None-Match') === '"snapshot-1"')
          return new Response(null, { status: 304 })
        return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
      }),
    )
    render(App)
    await screen.findByRole('button', { name: /Example issue/ })
    await waitFor(() => expect(referencesRequested).toBe(true))
    await tick()
    const normalizations = vi.mocked(normalizeKataUISnapshot).mock.calls.length
    expect(normalizations).toBeGreaterThan(0)
    await fireEvent(window, new Event('focus'))
    await waitFor(() => expect(requests).toHaveLength(2))
    await waitFor(() =>
      expect(
        screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled'),
      ).not.toBe('true'),
    )
    await tick()
    expect(normalizeKataUISnapshot).toHaveBeenCalledTimes(normalizations)
  })

  it('keeps the normalized project list when the revalidation after a project click returns unchanged', async () => {
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    history.replaceState(null, '', '/kata?view=all-open')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    let releaseRevalidation: (() => void) | undefined
    const revalidated = new Promise<void>((resolve) => {
      releaseRevalidation = resolve
    })
    const revalidations: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (target.pathname.endsWith('/api/v1/ui/references')) {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (request.headers.get('If-None-Match') === '"snapshot-1"') {
          revalidations.push(request)
          await revalidated
          return new Response(null, { status: 304 })
        }
        return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
      }),
    )
    render(App)
    await screen.findByRole('button', { name: /Example issue/ })

    const projectButton = [
      ...document.querySelectorAll<HTMLButtonElement>('.project-select-button'),
    ].find((button) => button.textContent?.includes('example-project'))!
    await fireEvent.click(projectButton)
    expect(screen.getByRole('heading', { name: 'example-project' })).not.toBeNull()
    await waitFor(() => expect(revalidations).toHaveLength(1))
    await tick()
    const normalizations = vi.mocked(normalizeKataUISnapshot).mock.calls.length

    releaseRevalidation!()
    await revalidated
    // Let the 304 reach the snapshot store and the shell before counting.
    await new Promise((resolve) => setTimeout(resolve, 0))
    await tick()

    expect(screen.getByRole('heading', { name: 'example-project' })).not.toBeNull()
    expect(normalizeKataUISnapshot).toHaveBeenCalledTimes(normalizations)
  })

  it.each([
    { pending: false, future: false, changed: false },
    { pending: true, future: false, changed: false },
    { pending: true, future: false, changed: true },
    { pending: false, future: true, changed: false },
  ])(
    'counts each submitted empty query after its visible results settle, %s',
    async ({ pending, future, changed }) => {
      sessionStorage.setItem(
        'kata.web.session.v1',
        JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
      )
      const events: unknown[] = []
      let opened = false
      let release: (() => void) | undefined
      let searched = false
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request =
            input instanceof Request
              ? input
              : new Request(new URL(String(input), window.location.origin), init)
          const target = new URL(request.url)
          if (target.pathname === '/api/v1/ui/telemetry') {
            const body = await jsonRecord(request.clone())
            if (body.event === 'app_opened') opened = true
            if (body.event === 'search_empty') events.push(body)
            return telemetryAccepted()
          }
          if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
          if (target.pathname.endsWith('/api/v1/ui/references'))
            return Response.json({ issues: [], labels: [], owners: [], projects: [] })
          const result = snapshot()
          if (target.searchParams.get('text') === 'missing') {
            searched = true
            if (pending)
              await new Promise<void>((resolve) => {
                release = resolve
              })
            if (future) result.collection[0]!.metadata = { scheduled_on: '9999-12-31' }
            else result.collection = []
          }
          return Response.json(result, { headers: { ETag: '"snapshot-outcome"' } })
        }),
      )
      render(App)
      const input = await screen.findByLabelText('Search tasks')
      await waitFor(() => expect(opened).toBe(true))
      await tick()
      await fireEvent.input(input, { target: { value: 'missing' } })
      await waitFor(() => expect(searched).toBe(true))
      expect(events).toEqual([])
      await fireEvent.keyDown(input, { key: 'Enter' })
      if (pending) {
        await fireEvent.keyDown(input, { key: 'Enter' })
        expect(events).toEqual([])
        if (changed) {
          await fireEvent.input(input, { target: { value: 'Example' } })
          await screen.findByRole('button', { name: /Example issue/ })
          release?.()
          await tick()
          expect(events).toEqual([])
          return
        }
        release?.()
      }
      await waitFor(() => expect(events).toHaveLength(1))
      expect(events).toEqual([{ event: 'search_empty', properties: { surface: 'web' } }])
    },
  )

  it.each([false, true])(
    'honors query memory and disabled outcome receipts, disabled=%s',
    async (disabled) => {
      sessionStorage.setItem(
        'kata.web.session.v1',
        JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
      )
      const telemetry: Record<string, unknown>[] = []
      let opened = false
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          const target = new URL(request.url)
          if (target.pathname === '/api/v1/ui/telemetry') {
            const body = await jsonRecord(request)
            telemetry.push(body)
            if (body.event === 'app_opened') opened = true
            return Response.json({ status: disabled ? 'disabled' : 'queued' }, { status: 202 })
          }
          if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
          if (target.pathname.endsWith('/references'))
            return Response.json({ issues: [], labels: [], owners: [], projects: [] })
          const result = snapshot()
          if (target.searchParams.get('text')?.startsWith('missing')) result.collection = []
          return Response.json(result, { headers: { ETag: '"query-memory"' } })
        }),
      )
      render(App)
      const input = await screen.findByLabelText('Search tasks')
      await waitFor(() => expect(opened).toBe(true))
      await tick()
      const outcomes = () =>
        telemetry.filter(({ event }) => event === 'search_empty' || event === 'error_shown')
      await fireEvent.input(input, { target: { value: 'missing' } })
      await screen.findByText('No tasks match')
      await fireEvent.keyDown(input, { key: 'Enter' })
      await tick()
      if (!disabled) await waitFor(() => expect(outcomes()).toHaveLength(1))
      await fireEvent.click(screen.getByRole('combobox', { name: 'Status: Open' }))
      await fireEvent.click(screen.getByRole('option', { name: 'All' }))
      await screen.findByText('No tasks match')
      await fireEvent.keyDown(input, { key: 'Enter' })
      await tick()
      expect(outcomes()).toHaveLength(disabled ? 0 : 1)
      for (const [index, query] of ['missing2', 'missing'].entries()) {
        await fireEvent.input(input, { target: { value: query } })
        await screen.findByText('No tasks match')
        await fireEvent.keyDown(input, { key: 'Enter' })
        await tick()
        if (!disabled) await waitFor(() => expect(outcomes()).toHaveLength(index + 2))
      }
      await fireEvent.input(input, { target: { value: 'missingx' } })
      await tick()
      await fireEvent.input(input, { target: { value: 'missing' } })
      await screen.findByText('No tasks match')
      await fireEvent.keyDown(input, { key: 'Enter' })
      await tick()
      if (!disabled) await waitFor(() => expect(outcomes()).toHaveLength(4))
      await fireEvent.keyDown(input, { key: 'Enter' })
      await tick()
      expect(outcomes()).toHaveLength(disabled ? 0 : 4)
    },
  )

  it('keeps anonymous search results current without posting outcomes', async () => {
    const telemetry: unknown[] = []
    const searches: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/ui/telemetry') {
          telemetry.push(await request.json())
          return new Response('', { status: 401 })
        }
        if (target.pathname === '/api/v1/ui/session/local') return new Response('', { status: 404 })
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (target.pathname.endsWith('/api/v1/ui/references'))
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        const result = snapshot()
        result.capabilities.writable = false
        result.capabilities.actor_policy = 'readonly'
        const text = target.searchParams.get('text')
        if (text) searches.push(text)
        if (text === 'missing') result.collection = []
        return Response.json(result, { headers: { ETag: '"anonymous-search"' } })
      }),
    )

    render(App)
    const input = await screen.findByLabelText('Search tasks')
    await fireEvent.input(input, { target: { value: 'missing' } })
    await waitFor(() => expect(searches).toContain('missing'))
    await screen.findByText('No tasks match')
    await fireEvent.keyDown(input, { key: 'Enter' })
    await tick()
    expect(telemetry).toEqual([])
    expect(screen.queryByRole('heading', { name: 'Sign in to Kata' })).toBeNull()
    await fireEvent.input(input, { target: { value: 'Example' } })
    await screen.findByRole('button', { name: /Example issue/ })
    expect(searches).toContain('Example')
  })

  it.each(['saved', 'too-large', 'missing-docbank'])(
    'refreshes authority and re-enables edit after a %s attachment upload',
    async (outcome) => {
      history.replaceState(null, '', '/kata?issue=01J00000000000000000000001#direct=1')
      sessionStorage.setItem(
        'kata.web.session.v1',
        JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
      )
      const base = snapshot()
      Object.assign(base.capabilities, { attachments: true, actor_policy: 'request' })
      const accepted = {
        ...base,
        selected: {
          state: 'available',
          issue: base.collection[0],
          comments: [],
          labels: [],
          links: [],
          recurrences: [],
          history: [],
        },
      }
      let finish!: (response: Response) => void
      const pending = new Promise<Response>((resolve) => {
        finish = resolve
      })
      let uploadURL: URL | undefined
      let uploadInit: RequestInit | undefined
      let snapshotReads = 0
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const url = new URL(
            input instanceof Request ? input.url : String(input),
            window.location.origin,
          )
          if (url.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
          if (url.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
          if (init?.method === 'POST' && url.pathname.endsWith('/attachments')) {
            uploadURL = url
            uploadInit = init
            return pending
          }
          if (url.pathname.endsWith('/ui/snapshot')) snapshotReads++
          return Response.json(accepted, { headers: { ETag: `"snapshot-${snapshotReads}"` } })
        }),
      )
      const view = render(App)
      await screen.findByRole('button', { name: 'Attach files' })
      const file = new File(['image'], 'screen.png', { type: 'image/png' })
      await fireEvent.change(view.container.querySelector('input[type="file"]')!, {
        target: { files: [file] },
      })
      await waitFor(() => expect(uploadURL).toBeDefined())
      const readsBeforeCompletion = snapshotReads
      expect(uploadURL!.searchParams.get('actor')).toBe('kata-web')
      expect(uploadURL!.pathname).toBe(
        '/api/v1/projects/7/issues/01J00000000000000000000001/attachments',
      )
      expect(uploadURL!.searchParams.get('name')).toBe('screen.png')
      expect(uploadInit?.body).toBe(file)
      const edit = screen.getByRole<HTMLButtonElement>('button', { name: 'Edit title' })
      expect(edit.disabled).toBe(true)
      if (outcome === 'saved')
        finish(
          Response.json({
            attachment_id: '01JB3Z6V2K8M4Q9T1X5W7Y0RNA',
            attachment: {
              name: 'screen.png',
              media_type: 'image/png',
              size: 5,
              docbank_version: '6f1c2e8a-2222-4222-8222-222222222222',
            },
          }),
        )
      else if (outcome === 'too-large')
        finish(Response.json({ error: { code: 'attachment_too_large' } }, { status: 413 }))
      else
        finish(
          Response.json(
            {
              error: {
                code: 'docbank_not_configured',
                hint: 'run kata docbank setup on the Kata server',
              },
            },
            { status: 503 },
          ),
        )
      if (outcome === 'saved')
        await waitFor(() => expect(snapshotReads).toBeGreaterThan(readsBeforeCompletion))
      await waitFor(() => expect(edit.disabled).toBe(false))
      if (outcome === 'too-large')
        expect(screen.getByRole('alert').textContent).toContain('attachment_too_large')
      // The failed upload reads as a Docbank gap, never as an uncertain write.
      if (outcome === 'missing-docbank') {
        await screen.findByText(/isn't connected to Docbank/)
        expect(screen.queryByText(/write result is uncertain/)).toBeNull()
      }
    },
  )

  it('renders the Kata application shell while loading', () => {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    render(App)

    expect(screen.getByRole('main', { name: 'Kata' })).not.toBeNull()
    expect(screen.getByRole('status', { name: 'Loading' })).not.toBeNull()
    expect(screen.queryByText('Loading…')).toBeNull()
  })

  it('opens a direct local tab with a transparent browser session', async () => {
    const paths: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const target = new URL(
          input instanceof Request ? input.url : String(input),
          window.location.origin,
        )
        if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
        paths.push(target.pathname)
        if (target.pathname === '/api/v1/ui/session/local') {
          return new Response(
            JSON.stringify({
              session: 'local-session',
              csrf: 'local-csrf',
              return_path: '/kata',
              writable: true,
              updates: 'poll',
              actor_policy: 'request',
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } },
          )
        }
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        expect(
          input instanceof Request
            ? input.headers.get('X-Kata-Web-Session')
            : new Headers(init?.headers).get('X-Kata-Web-Session'),
        ).toBe('local-session')
        return new Response(JSON.stringify(snapshot()), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: '"snapshot-1"' },
        })
      }),
    )

    render(App)

    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    expect(paths.slice(0, 3)).toEqual([
      '/api/v1/ui/session/local',
      '/api/v1/ui/daemons',
      '/api/v1/ui/proxy/api/v1/ui/snapshot',
    ])
    expect(sessionStorage.getItem('kata.web.session.v1')).toContain('local-session')
  })

  it.each([false, true])(
    'refreshes the daemon menu without changing the workspace, failure: %s',
    async (failure) => {
      sessionStorage.setItem(
        'kata.web.session.v1',
        JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
      )
      let snapshotReads = 0
      let rosterRequests = 0
      const failedResponse = new Response('', { status: 403 })
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          const url = new URL(request.url)
          if (url.pathname === '/api/v1/ui/daemons') {
            rosterRequests++
            if (rosterRequests === 1)
              return Response.json({
                daemons: [
                  {
                    id: 'local',
                    url: '',
                    local: true,
                    default: true,
                    auth: 'none',
                    health: 'connected',
                  },
                ],
              })
            if (failure) return failedResponse
            return Response.json({
              daemons: [
                {
                  id: 'local',
                  url: '',
                  local: true,
                  default: false,
                  auth: 'none',
                  health: 'connected',
                },
                {
                  id: 'hub',
                  url: 'https://hub.example',
                  default: true,
                  auth: 'none',
                  health: 'connected',
                },
              ],
            })
          }
          if (url.pathname.endsWith('/api/v1/ui/snapshot')) {
            if (url.searchParams.get('limit') === '200') return emptyPage()
            snapshotReads++
            return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
          }
          if (url.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }),
      )
      render(App)
      expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
      const reads = snapshotReads
      const route = window.location.href
      await fireEvent.click(screen.getByTestId('daemon-chip'))
      await waitFor(() => expect(rosterRequests).toBe(2))
      await tick()
      if (failure) {
        expect(screen.queryByRole('alert')).toBeNull()
      } else {
        expect(await screen.findByTestId('daemon-row-hub')).not.toBeNull()
      }
      expect(screen.getByTestId('daemon-row-local')).not.toBeNull()
      expect(screen.getByTestId('daemon-chip').textContent).toContain('local')
      expect(screen.getByRole('region', { name: 'Kata workspace' })).not.toBeNull()
      expect(snapshotReads).toBe(reads)
      expect(window.location.href).toBe(route)
    },
  )

  it('offers the local fallback when the automatic daemon goes down', async () => {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const rosterHeaders: Array<string | null> = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const path = new URL(request.url).pathname
        if (path === '/api/v1/ui/daemons') {
          rosterHeaders.push(request.headers.get('X-Kata-Web-Daemon'))
          const daemons =
            rosterHeaders.length === 1 || rosterHeaders.at(-1) === 'hub'
              ? [
                  {
                    id: 'hub',
                    url: 'https://hub.example',
                    default: true,
                    auth: 'none',
                    health: rosterHeaders.length === 1 ? 'connected' : 'down',
                  },
                ]
              : [
                  {
                    id: 'local',
                    url: '',
                    local: true,
                    default: true,
                    auth: 'none',
                    health: 'connected',
                  },
                ]
          return Response.json({ daemons })
        }
        if (path === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (path.endsWith('/api/v1/ui/snapshot'))
          return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
        return Response.json({ issues: [], labels: [], owners: [], projects: [] })
      }),
    )
    render(App)
    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    await fireEvent.click(screen.getByTestId('daemon-chip'))
    expect(await screen.findByTestId('daemon-row-local')).not.toBeNull()
    expect(rosterHeaders).toEqual([null, null])
    expect(screen.getByTestId('daemon-chip').textContent).toContain('hub')
    expect(screen.getByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    await fireEvent.click(screen.getByTestId('daemon-row-local'))
    await waitFor(() => expect(screen.getByTestId('daemon-chip').textContent).toContain('local'))
    await fireEvent.click(screen.getByTestId('daemon-chip'))
    await waitFor(() => expect(rosterHeaders.at(-1)).toBe('local'))
  })

  it.each([false, true])(
    'honors an explicitly selected gateway daemon on first authority load, down: %s',
    async (down) => {
      vi.useFakeTimers()
      const id = down ? 'hub-a' : 'example-remote'
      sessionStorage.setItem('kata.web.daemon.v1', 'example-local')
      history.replaceState(null, '', `/kata#daemon=${id}`)
      sessionStorage.setItem(
        'kata.web.session.v1',
        JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
      )
      const selected: Array<string | null> = []
      let rosterSelection: string | null = null
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          const path = new URL(request.url).pathname
          if (path === '/api/v1/ui/daemons') {
            rosterSelection = request.headers.get('X-Kata-Web-Daemon')
            return Response.json({
              daemons: [
                ...daemonRoster().daemons,
                ...(rosterSelection === id
                  ? [
                      {
                        id,
                        url: 'https://daemon.example',
                        default: false,
                        auth: 'none',
                        health: down ? 'down' : 'connected',
                      },
                    ]
                  : []),
              ],
            })
          }
          if (path.endsWith('/api/v1/ui/references')) {
            return Response.json({ issues: [], labels: [], owners: [], projects: [] })
          }
          if (path === '/api/v1/ui/telemetry') return telemetryAccepted()
          if (path.endsWith('/api/v1/ui/snapshot')) {
            selected.push(request.headers.get('X-Kata-Web-Daemon'))
            if (down) return new Response('', { status: 502 })
          }
          return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
        }),
      )

      render(App)
      await vi.advanceTimersByTimeAsync(0)
      if (down) {
        await vi.advanceTimersByTimeAsync(7000)
        await tick()
        expect(screen.getByRole('alert')).not.toBeNull()
        expect(screen.getByTestId('daemon-chip').textContent).toContain('hub-a')
      } else {
        expect(screen.getByRole('region', { name: 'Kata workspace' })).not.toBeNull()
      }
      expect(rosterSelection).toBe(id)
      expect(sessionStorage.getItem('kata.web.daemon.v1')).toBe(id)
      expect(selected.length).toBeGreaterThan(0)
      expect(selected.every((selection) => selection === id)).toBe(true)
    },
  )

  it('keeps an explicitly direct daemon pinned across reload', async () => {
    history.replaceState(null, '', '/kata#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const snapshotRequests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const path = new URL(request.url).pathname
        if (path === '/api/v1/ui/daemons') {
          return Response.json({
            daemons: [
              {
                id: 'example-other',
                url: 'https://daemon.example',
                default: true,
                auth: 'token',
                health: 'connected',
              },
            ],
          })
        }
        if (path === '/api/v1/ui/references') {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (path === '/api/v1/ui/snapshot') {
          if (new URL(request.url).searchParams.get('limit') === '200') return emptyPage()
          snapshotRequests.push(request)
          return Response.json(snapshot(), {
            headers: { ETag: `"snapshot-${snapshotRequests.length}"` },
          })
        }
        throw new Error(`Unexpected request: ${request.method} ${path}`)
      }),
    )

    render(App)
    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    cleanup()

    render(App)
    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    expect(screen.queryByRole('button', { name: /example-other/ })).toBeNull()
    expect(snapshotRequests).toHaveLength(2)
    expect(
      snapshotRequests.every((request) => request.headers.get('X-Kata-Web-Daemon') === null),
    ).toBe(true)
  })

  it('does not activate an incompatible configured default', async () => {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const selected: Array<string | null> = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const path = new URL(request.url).pathname
        if (path === '/api/v1/ui/daemons') {
          return Response.json({
            daemons: [
              {
                id: 'example-legacy',
                url: 'https://daemon.example',
                default: true,
                auth: 'none',
                health: 'upgrade_required',
              },
              {
                id: 'example-local',
                url: '',
                default: false,
                auth: 'none',
                health: 'connected',
              },
            ],
          })
        }
        if (path.endsWith('/api/v1/ui/references')) {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (path === '/api/v1/ui/telemetry') return telemetryAccepted()
        selected.push(request.headers.get('X-Kata-Web-Daemon'))
        return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
      }),
    )

    render(App)

    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    expect(selected[0]).toBe('example-local')
  })

  it('does not fall through to local authority when every configured daemon is incompatible', async () => {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    let snapshotReads = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const path = new URL(request.url).pathname
        if (path === '/api/v1/ui/daemons') {
          return Response.json({
            daemons: [
              {
                id: 'example-legacy',
                url: 'https://daemon.example',
                default: true,
                auth: 'none',
                health: 'upgrade_required',
              },
            ],
          })
        }
        if (path.endsWith('/api/v1/ui/snapshot')) {
          snapshotReads += 1
          return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
        }
        throw new Error(`Unexpected request: ${request.method} ${path}`)
      }),
    )

    render(App)

    expect((await screen.findByRole('alert')).textContent).toContain(
      'No compatible Kata daemon is available',
    )
    expect(snapshotReads).toBe(0)
    expect(screen.queryByRole('region', { name: 'Kata workspace' })).toBeNull()
  })

  it.each([false, true])(
    'recovers an initial daemon roster failure, exhausted: %s',
    async (exhausted) => {
      vi.useFakeTimers()
      sessionStorage.setItem(
        'kata.web.session.v1',
        JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
      )
      let reads = 0
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL) => {
          const target = new URL(requestURL(input), window.location.origin)
          if (target.pathname === '/api/v1/ui/daemons') {
            reads++
            return reads <= (exhausted ? 4 : 1)
              ? new Response('', { status: 503 })
              : Response.json(daemonRoster())
          }
          if (target.pathname.endsWith('/api/v1/ui/snapshot'))
            return Response.json(snapshot(), { headers: { ETag: '"snapshot"' } })
          return Response.json({})
        }),
      )
      render(App)
      await vi.advanceTimersByTimeAsync(0)
      expect(screen.queryByRole('button', { name: 'Try again' })).toBeNull()
      await vi.advanceTimersByTimeAsync(exhausted ? 7000 : 1000)
      await tick()
      if (exhausted) {
        await fireEvent.click(screen.getByRole('button', { name: 'Try again' }))
        await vi.advanceTimersByTimeAsync(0)
        await tick()
      }
      expect(screen.getByRole('button', { name: /Example issue/ })).not.toBeNull()
      expect(reads).toBe(exhausted ? 5 : 2)
    },
  )

  it('cancels pending daemon roster retries on unmount', async () => {
    vi.useFakeTimers()
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    let reads = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        if (new URL(requestURL(input), window.location.origin).pathname === '/api/v1/ui/daemons')
          reads++
        return new Response('', { status: 503 })
      }),
    )
    render(App)
    await vi.advanceTimersByTimeAsync(0)
    cleanup()
    await vi.advanceTimersByTimeAsync(7000)
    expect(reads).toBe(1)
  })

  it('does not fall through to local authority when the initial roster is empty', async () => {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    let snapshotReads = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const target = new URL(requestURL(input), window.location.origin)
        if (target.pathname === '/api/v1/ui/daemons') return Response.json({ daemons: [] })
        if (target.pathname === '/api/v1/ui/snapshot') {
          snapshotReads += 1
          return Response.json(snapshot(), { headers: { ETag: '"local-snapshot"' } })
        }
        throw new Error(`Unexpected request: ${target.pathname}`)
      }),
    )

    render(App)

    expect((await screen.findByRole('alert')).textContent).toContain(
      'Check that Kata is running, then try again.',
    )
    expect(screen.getByRole('button', { name: 'Try again' })).not.toBeNull()
    expect(snapshotReads).toBe(0)
    expect(screen.queryByRole('region', { name: 'Kata workspace' })).toBeNull()
  })

  it('shows token login when a fresh tab roster requires authentication', async () => {
    const paths: string[] = []
    let snapshotReads = 0
    let releaseRoster!: (response: Response) => void
    const rosterResponse = new Promise<Response>((resolve) => {
      releaseRoster = resolve
    })
    let markRosterClassified!: () => void
    const rosterClassified = new Promise<void>((resolve) => {
      markRosterClassified = resolve
    })
    const authenticationChallenge = new Proxy(
      new Response('', {
        status: 401,
        headers: { 'X-Kata-Web-Authentication': 'login' },
      }),
      {
        get(target, property) {
          if (property === 'status') queueMicrotask(() => queueMicrotask(markRosterClassified))
          const value: unknown = Reflect.get(target, property, target)
          return value
        },
      },
    )
    let markRosterRequested!: () => void
    const rosterRequested = new Promise<void>((resolve) => {
      markRosterRequested = resolve
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const target = new URL(requestURL(input), window.location.origin)
        paths.push(target.pathname)
        if (target.pathname === '/api/v1/ui/session/local') {
          return new Response('', { status: 404 })
        }
        if (target.pathname === '/api/v1/ui/daemons') {
          markRosterRequested()
          return rosterResponse
        }
        if (target.pathname.endsWith('/api/v1/ui/snapshot')) {
          snapshotReads += 1
        }
        throw new Error(`Unexpected request: ${target.pathname}`)
      }),
    )

    render(App)
    await rosterRequested
    releaseRoster(authenticationChallenge)
    await rosterClassified
    await tick()

    expect(screen.getByRole('form', { name: 'Log in' })).not.toBeNull()
    expect(screen.queryByRole('heading', { name: 'Log in', level: 1 })).not.toBeNull()
    expect(screen.queryByRole('alert')).toBeNull()
    expect(screen.queryByRole('button', { name: 'Try again' })).toBeNull()
    expect(snapshotReads).toBe(0)
    expect(paths).toEqual(['/api/v1/ui/session/local', '/api/v1/ui/daemons'])
  })

  it('replaces roster recovery with token login after an authenticated retry', async () => {
    let rosterReads = 0
    let releaseRoster!: (response: Response) => void
    const rosterResponse = new Promise<Response>((resolve) => {
      releaseRoster = resolve
    })
    let markRosterClassified!: () => void
    const rosterClassified = new Promise<void>((resolve) => {
      markRosterClassified = resolve
    })
    const authenticationChallenge = new Proxy(
      new Response('', {
        status: 401,
        headers: { 'X-Kata-Web-Authentication': 'login' },
      }),
      {
        get(target, property) {
          if (property === 'status') queueMicrotask(() => queueMicrotask(markRosterClassified))
          const value: unknown = Reflect.get(target, property, target)
          return value
        },
      },
    )
    let markRosterRequested!: () => void
    const rosterRequested = new Promise<void>((resolve) => {
      markRosterRequested = resolve
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const target = new URL(requestURL(input), window.location.origin)
        if (target.pathname === '/api/v1/ui/session/local') {
          return new Response('', { status: 404 })
        }
        if (target.pathname === '/api/v1/ui/daemons') {
          rosterReads += 1
          if (rosterReads === 1) return new Response('', { status: 403 })
          markRosterRequested()
          return rosterResponse
        }
        throw new Error(`Unexpected request: ${target.pathname}`)
      }),
    )

    render(App)

    expect((await screen.findByRole('alert')).textContent).toContain(
      'Check that Kata is running, then try again.',
    )
    await fireEvent.click(screen.getByRole('button', { name: 'Try again' }))
    await rosterRequested
    releaseRoster(authenticationChallenge)
    await rosterClassified
    await tick()
    expect(screen.getByRole('form', { name: 'Log in' })).not.toBeNull()
    expect(screen.queryByRole('alert')).toBeNull()
    expect(screen.queryByText('Check that Kata is running, then try again.')).toBeNull()
  })

  it('keeps roster recovery when a delayed 401 belongs to superseded credentials', async () => {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'expired-session', csrf: 'expired-csrf' }),
    )
    let releaseRoster!: (response: Response) => void
    const rosterResponse = new Promise<Response>((resolve) => {
      releaseRoster = resolve
    })
    let markRosterRequested!: () => void
    const rosterRequested = new Promise<void>((resolve) => {
      markRosterRequested = resolve
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const target = new URL(requestURL(input), window.location.origin)
        if (target.pathname === '/api/v1/ui/daemons') {
          markRosterRequested()
          return rosterResponse
        }
        throw new Error(`Unexpected request: ${target.pathname}`)
      }),
    )

    render(App)
    await rosterRequested
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'renewed-session', csrf: 'renewed-csrf' }),
    )
    releaseRoster(
      new Response('', {
        status: 401,
        headers: { 'X-Kata-Web-Authentication': 'login' },
      }),
    )

    expect((await screen.findByRole('alert')).textContent).toContain(
      'Check that Kata is running, then try again.',
    )
    expect(screen.getByRole('button', { name: 'Try again' })).not.toBeNull()
    expect(sessionStorage.getItem('kata.web.session.v1')).toContain('renewed-session')
  })

  it('opens a trusted-proxy tab without presenting token login', async () => {
    history.replaceState(null, '', '/kata#direct=1')
    const paths: string[] = []
    let authorized = false
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const target = new URL(requestURL(input), window.location.origin)
        paths.push(target.pathname)
        if (target.pathname === '/api/v1/ui/session/local') {
          return new Response('', { status: 404 })
        }
        if (target.pathname === '/api/v1/ui/session/proxy') {
          authorized = true
          return Response.json({
            session: 'proxy-session',
            csrf: 'proxy-csrf',
            return_path: '/kata',
            writable: true,
            updates: 'poll',
            actor_policy: 'identity',
          })
        }
        if (!authorized) {
          return new Response('', {
            status: 401,
            headers: { 'X-Kata-Web-Authentication': 'proxy' },
          })
        }
        return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
      }),
    )

    render(App)

    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    expect(paths).toContain('/api/v1/ui/session/proxy')
    expect(screen.queryByRole('heading', { name: 'Connect to Kata' })).toBeNull()
  })

  it('retries proxy sign-in from the signed-out page', async () => {
    history.replaceState(null, '', '/kata?view=all-open')
    const roster = daemonRoster()
    roster.daemons.push({ ...daemonRoster().daemons[0]!, id: 'example-remote', default: false })
    let attempts = 0
    let release: (response: Response) => void = () => {}
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const target = new URL(requestURL(input), window.location.origin)
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(roster)
        if (target.pathname === '/api/v1/ui/session/proxy') {
          attempts += 1
          if (attempts === 2) return new Promise<Response>((resolve) => (release = resolve))
          if (attempts < 3) return new Response('', { status: 401 })
          return Response.json({
            session: 'proxy-session',
            csrf: 'proxy-csrf',
            return_path: '/kata?view=all-open',
            writable: true,
            updates: 'poll',
            actor_policy: 'identity',
          })
        }
        if (attempts < 3) {
          return new Response('', {
            status: 401,
            headers: { 'X-Kata-Web-Authentication': 'proxy' },
          })
        }
        return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
      }),
    )

    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Sign in' }))
    expect(screen.queryByRole('button', { name: /Switch Kata daemon/ })).toBeNull()
    expect(screen.queryByRole('heading', { name: "Kata couldn't load this workspace" })).toBeNull()
    release(new Response('', { status: 401 }))
    const failure = await screen.findByText("Couldn't sign in. Try again.")
    const signIn = screen.getByRole('button', { name: 'Sign in' })
    expect(failure.compareDocumentPosition(signIn) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    await fireEvent.click(signIn)
    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    expect(window.location.search).toBe('?view=all-open')
    expect(attempts).toBe(3)
  })

  it('says when a server has no browser sign-in', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(
        async () =>
          new Response('', {
            status: 401,
            headers: { 'X-Kata-Web-Authentication': 'unavailable' },
          }),
      ),
    )

    render(App)

    expect(
      await screen.findByText("This Kata server isn't set up for browser sign-in."),
    ).not.toBeNull()
    expect(screen.queryByRole('button', { name: 'Sign in' })).toBeNull()
    expect(
      screen.queryByText(
        "Kata refused this browser's sign-in. Use a browser on the computer running Kata.",
      ),
    ).toBeNull()
  })

  it('retries local sign-in from the same tab after a refusal', async () => {
    history.replaceState(null, '', '/kata?view=all-open')
    let attempts = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const target = new URL(requestURL(input), window.location.origin)
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (target.pathname.endsWith('/api/v1/ui/references')) {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname === '/api/v1/ui/session/local') {
          attempts += 1
          if (attempts === 1) return new Response('', { status: 404 })
          return Response.json({
            session: 'local-session',
            csrf: 'local-csrf',
            return_path: '/kata?view=all-open',
            writable: true,
            updates: 'poll',
            actor_policy: 'identity',
          })
        }
        if (attempts < 2) {
          return new Response('', {
            status: 401,
            headers: { 'X-Kata-Web-Authentication': 'loopback' },
          })
        }
        return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
      }),
    )

    render(App)

    expect(
      await screen.findByText(
        "Kata refused this browser's sign-in. Use a browser on the computer running Kata.",
      ),
    ).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Sign in' }))
    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    expect(window.location.search).toBe('?view=all-open')
    expect(attempts).toBe(2)
  })

  it('leaves loading and clears stale tab credentials when snapshot authority expires', async () => {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'expired-session', csrf: 'expired-csrf' }),
    )
    vi.stubGlobal(
      'fetch',
      vi.fn(
        async () =>
          new Response('', {
            status: 401,
            headers: { 'X-Kata-Web-Authentication': 'loopback' },
          }),
      ),
    )

    render(App)

    expect(await screen.findByRole('heading', { name: 'Sign in to Kata' })).not.toBeNull()
    expect(sessionStorage.getItem('kata.web.session.v1')).toBeNull()
    expect(screen.queryByText('Loading…')).toBeNull()
  })

  it('renews an expired session on a server-advertised custom loopback origin', async () => {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'expired-session', csrf: 'expired-csrf' }),
    )
    let snapshotReads = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const target = new URL(requestURL(input), window.location.origin)
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (target.pathname === '/api/v1/ui/session/local') {
          return new Response(
            JSON.stringify({
              session: 'renewed-session',
              csrf: 'renewed-csrf',
              return_path: '/kata',
              writable: true,
              updates: 'poll',
              actor_policy: 'request',
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } },
          )
        }
        if (target.pathname.endsWith('/api/v1/ui/references')) {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.searchParams.get('limit') === '200') return emptyPage()
        snapshotReads += 1
        if (snapshotReads === 1)
          return new Response('', {
            status: 401,
            headers: { 'X-Kata-Web-Authentication': 'loopback' },
          })
        return new Response(JSON.stringify(snapshot()), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: '"snapshot-1"' },
        })
      }),
    )

    render(App)

    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    await waitFor(() =>
      expect(sessionStorage.getItem('kata.web.session.v1')).toContain('renewed-session'),
    )
  })

  it('fences stored task drafts before renewed workspace loading completes', async () => {
    sessionStorage.setItem('kata.web.login-id.v1', 'login')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'expired', csrf: 'old' }),
    )
    const drafts = new TaskDrafts(
      () => ['/kata', 'example-local'],
      () => 'login',
    )
    drafts.sync('comment', 'task', { text: 'old comment', stale: false })
    let expired = true
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const path = new URL(requestURL(input), window.location.origin).pathname
        if (path === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (path === '/api/v1/ui/session/local')
          return Response.json({
            session: 'renewed',
            csrf: 'new',
            return_path: '/kata',
            writable: true,
            updates: 'poll',
            actor_policy: 'request',
          })
        if (path.endsWith('/api/v1/ui/references'))
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        if (expired) {
          expired = false
          return new Response('', {
            status: 401,
            headers: { 'X-Kata-Web-Authentication': 'loopback' },
          })
        }
        return new Promise<Response>(() => {})
      }),
    )
    render(App)
    await waitFor(() => expect(sessionStorage.getItem('kata.web.session.v1')).toContain('renewed'))
    const restored = new TaskDrafts(
      () => ['/kata', 'example-local'],
      () => 'login',
    )
    expect(restored.comments.take('task', () => false)?.fence).toBe(-1)
  })

  it('ignores a delayed expired-session 401 while renewed authority is loading', async () => {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'expired-session', csrf: 'expired-csrf' }),
    )
    let referenceReads = 0
    let snapshotReads = 0
    let releaseExpiredReference!: (response: Response) => void
    const expiredReference = new Promise<Response>((resolve) => {
      releaseExpiredReference = resolve
    })
    let releaseRenewedSnapshot!: (response: Response) => void
    const renewedSnapshot = new Promise<Response>((resolve) => {
      releaseRenewedSnapshot = resolve
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (target.pathname === '/api/v1/ui/session/local') {
          return Response.json({
            session: 'renewed-session',
            csrf: 'renewed-csrf',
            return_path: (await jsonRecord(request)).return_path,
            writable: true,
            updates: 'poll',
            actor_policy: 'identity',
          })
        }
        if (target.pathname.endsWith('/api/v1/ui/references')) {
          referenceReads += 1
          if (referenceReads === 1) return expiredReference
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname.endsWith('/api/v1/ui/snapshot')) {
          if (target.searchParams.get('limit') === '200') return emptyPage()
          snapshotReads += 1
          if (snapshotReads === 2) {
            return new Response('', {
              status: 401,
              headers: { 'X-Kata-Web-Authentication': 'loopback' },
            })
          }
          if (snapshotReads === 3) return renewedSnapshot
          return Response.json(snapshot(), { headers: { ETag: `"snapshot-${snapshotReads}"` } })
        }
        throw new Error(`Unexpected request: ${request.method} ${target.pathname}`)
      }),
    )

    render(App)
    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    await waitFor(() => expect(referenceReads).toBe(1))
    await fireEvent.click(screen.getByRole('button', { name: 'Logbook' }))
    await waitFor(() =>
      expect(sessionStorage.getItem('kata.web.session.v1')).toContain('renewed-session'),
    )
    await waitFor(() => expect(snapshotReads).toBe(3))

    releaseExpiredReference(
      new Response('', {
        status: 401,
        headers: { 'X-Kata-Web-Authentication': 'loopback' },
      }),
    )
    await new Promise((resolve) => setTimeout(resolve, 0))
    releaseRenewedSnapshot(Response.json(snapshot(), { headers: { ETag: '"renewed-snapshot"' } }))

    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    expect(sessionStorage.getItem('kata.web.session.v1')).toContain('renewed-session')
  })

  it('reloads the configured daemon roster after transparent reauthentication', async () => {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'expired-session', csrf: 'expired-csrf' }),
    )
    let rosterReads = 0
    let snapshotReads = 0
    const snapshotRequests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/ui/daemons') {
          rosterReads += 1
          if (rosterReads === 1) {
            return Response.json({
              daemons: [
                { id: 'example-old', url: '', default: true, auth: 'none', health: 'connected' },
              ],
            })
          }
          return Response.json({
            daemons: [
              { id: 'example-local', url: '', default: false, auth: 'none', health: 'connected' },
              {
                id: 'example-remote',
                url: 'https://daemon.example',
                default: true,
                auth: 'token',
                health: 'connected',
              },
            ],
          })
        }
        if (target.pathname === '/api/v1/ui/session/local') {
          return Response.json({
            session: 'renewed-session',
            csrf: 'renewed-csrf',
            return_path: (await jsonRecord(request)).return_path,
            writable: true,
            updates: 'poll',
            actor_policy: 'request',
          })
        }
        if (target.pathname.endsWith('/api/v1/ui/references')) {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname.endsWith('/api/v1/ui/snapshot')) {
          if (target.searchParams.get('limit') === '200') return emptyPage()
          snapshotReads += 1
          snapshotRequests.push(request)
          if (snapshotReads === 2) {
            return new Response('', {
              status: 401,
              headers: { 'X-Kata-Web-Authentication': 'loopback' },
            })
          }
          return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
        }
        throw new Error(`Unexpected request: ${request.method} ${target.pathname}`)
      }),
    )

    render(App)

    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    await waitFor(() =>
      expect(snapshotRequests.at(-1)?.headers.get('X-Kata-Web-Daemon')).toBe('example-old'),
    )
    await fireEvent.click(screen.getByRole('button', { name: 'Logbook' }))
    await waitFor(() => expect(rosterReads).toBe(2))
    await waitFor(() =>
      expect(snapshotRequests.at(-1)?.headers.get('X-Kata-Web-Daemon')).toBe('example-remote'),
    )
  })

  it('keeps roster recovery when a roster 401 is suppressed during session renewal', async () => {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'expired-session', csrf: 'expired-csrf' }),
    )
    let rosterReads = 0
    let snapshotReads = 0
    const snapshotDaemons: Array<string | null> = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/ui/daemons') {
          rosterReads += 1
          if (rosterReads === 1) {
            return Response.json({
              daemons: [
                {
                  id: 'example-remote',
                  url: 'https://daemon.example',
                  default: true,
                  auth: 'token',
                  health: 'connected',
                },
              ],
            })
          }
          return new Response('', {
            status: 401,
            headers: { 'X-Kata-Web-Authentication': 'loopback' },
          })
        }
        if (target.pathname === '/api/v1/ui/session/local') {
          return Response.json({
            session: 'renewed-session',
            csrf: 'renewed-csrf',
            return_path: (await jsonRecord(request)).return_path,
            writable: true,
            updates: 'poll',
            actor_policy: 'request',
          })
        }
        if (target.pathname.endsWith('/api/v1/ui/references')) {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname.endsWith('/api/v1/ui/snapshot')) {
          if (target.searchParams.get('limit') === '200') return emptyPage()
          snapshotReads += 1
          snapshotDaemons.push(request.headers.get('X-Kata-Web-Daemon'))
          if (snapshotReads === 2) {
            return new Response('', {
              status: 401,
              headers: { 'X-Kata-Web-Authentication': 'loopback' },
            })
          }
          const body = snapshot()
          if (snapshotReads > 2) {
            body.collection = body.collection.map((issue, index) =>
              index === 0 ? { ...issue, title: 'Wrong workspace issue' } : issue,
            )
          }
          return Response.json(body, { headers: { ETag: `"snapshot-${snapshotReads}"` } })
        }
        throw new Error(`Unexpected request: ${request.method} ${target.pathname}`)
      }),
    )

    render(App)
    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Logbook' }))

    expect((await screen.findByRole('alert')).textContent).toContain(
      'Check that Kata is running, then try again.',
    )
    expect(screen.getByRole('button', { name: 'Try again' })).not.toBeNull()
    expect(snapshotDaemons).toEqual(['example-remote', 'example-remote'])
    expect(screen.queryByText('Wrong workspace issue')).toBeNull()
    expect(sessionStorage.getItem('kata.web.session.v1')).toBeNull()
  })

  it('clears stale authority before activating a roster replacement', async () => {
    history.replaceState(null, '', '/kata?view=all-open')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'expired-session', csrf: 'expired-csrf' }),
    )
    let rosterReads = 0
    let snapshotReads = 0
    let releaseRoster!: () => void
    const replacement = new Promise<void>((resolve) => (releaseRoster = resolve))
    const oldSnapshot = snapshot()
    oldSnapshot.collection[0]!.metadata = { teammate: 'reviewer' }
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/ui/daemons') {
          rosterReads += 1
          const id = rosterReads === 1 ? 'example-old' : 'example-new'
          if (rosterReads === 2) await replacement
          return Response.json({
            daemons: [{ id, url: '', default: true, auth: 'none', health: 'connected' }],
          })
        }
        if (target.pathname === '/api/v1/ui/session/local') {
          return Response.json({
            session: 'renewed-session',
            csrf: 'renewed-csrf',
            return_path: (await jsonRecord(request)).return_path,
            writable: true,
            updates: 'poll',
            actor_policy: 'request',
          })
        }
        if (target.pathname.endsWith('/api/v1/ui/references')) {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname.endsWith('/api/v1/ui/snapshot')) {
          if (target.searchParams.get('limit') === '200') return emptyPage()
          snapshotReads += 1
          if (snapshotReads === 1) return Response.json(oldSnapshot, { headers: { ETag: '"old"' } })
          if (snapshotReads === 2) {
            return new Response('', {
              status: 401,
              headers: { 'X-Kata-Web-Authentication': 'loopback' },
            })
          }
          return Response.json({ error: { code: 'daemon_unavailable' } }, { status: 503 })
        }
        throw new Error(`Unexpected request: ${request.method} ${target.pathname}`)
      }),
    )

    render(App)
    expect(await screen.findByText('Example issue')).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Logbook' }))
    await waitFor(() => expect(rosterReads).toBe(2))
    expect(screen.getByText('Example issue')).not.toBeNull()

    releaseRoster()
    await waitFor(() => expect(screen.queryByText('Example issue')).toBeNull())
  })

  it('does not resume snapshot authority after the application unmounts', async () => {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    let releaseRoster!: (response: Response) => void
    const roster = new Promise<Response>((resolve) => {
      releaseRoster = resolve
    })
    const paths: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const target = new URL(requestURL(input), window.location.origin)
        if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
        paths.push(target.pathname)
        if (target.pathname === '/api/v1/ui/daemons') return roster
        return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
      }),
    )

    render(App)
    await waitFor(() => expect(paths).toEqual(['/api/v1/ui/daemons']))
    cleanup()
    releaseRoster(Response.json(daemonRoster()))
    await new Promise((resolve) => setTimeout(resolve, 0))

    expect(paths).toEqual(['/api/v1/ui/daemons'])
  })

  it.each([false, true])(
    'recovers an initial snapshot failure, exhausted: %s',
    async (exhausted) => {
      vi.useFakeTimers()
      history.replaceState(null, '', '/kata?view=all-open#direct=1')
      sessionStorage.setItem(
        'kata.web.session.v1',
        JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
      )
      let snapshotReads = 0
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL) => {
          const target = new URL(requestURL(input), window.location.origin)
          if (target.pathname !== '/api/v1/ui/snapshot') return Response.json({})
          if (target.searchParams.get('limit') === '200') return emptyPage()
          snapshotReads++
          if (snapshotReads <= (exhausted ? 4 : 1)) return new Response('', { status: 503 })
          return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
        }),
      )
      render(App)
      await vi.advanceTimersByTimeAsync(0)
      expect(screen.queryByRole('button', { name: 'Retry' })).toBeNull()
      await vi.advanceTimersByTimeAsync(exhausted ? 7000 : 1000)
      await tick()
      if (exhausted) {
        expect(screen.getByRole('alert').textContent).toContain("Couldn't load workspace")
        await fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
        await vi.advanceTimersByTimeAsync(0)
        await tick()
      }
      expect(screen.getByRole('button', { name: /Example issue/ })).not.toBeNull()
      expect(screen.queryByRole('button', { name: 'Retry' })).toBeNull()
      expect(snapshotReads).toBe(exhausted ? 5 : 2)
    },
  )

  it('fences browser authority when project creation rejects the session', async () => {
    history.replaceState(null, '', '/kata#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'revoked-session', csrf: 'revoked-csrf' }),
    )
    let revoked = false
    const fetcher = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const method = input instanceof Request ? input.method : (init?.method ?? 'GET')
      const target = new URL(
        input instanceof Request ? input.url : String(input),
        window.location.origin,
      )
      if (method === 'POST' && target.pathname === '/api/v1/projects') {
        revoked = true
        return new Response('', {
          status: 401,
          headers: { 'X-Kata-Web-Authentication': 'loopback' },
        })
      }
      if (method === 'POST' && target.pathname === '/api/v1/ui/session/local') {
        return new Response('', { status: 404 })
      }
      if (revoked && target.pathname === '/api/v1/ui/snapshot') {
        return new Response('', {
          status: 401,
          headers: { 'X-Kata-Web-Authentication': 'loopback' },
        })
      }
      return new Response(JSON.stringify(snapshot()), {
        status: 200,
        headers: { 'Content-Type': 'application/json', ETag: '"snapshot-1"' },
      })
    })
    vi.stubGlobal('fetch', fetcher)

    render(App)
    await screen.findByText('1 task')
    await fireEvent.click(await screen.findByRole('button', { name: 'New project' }))
    const input = screen.getByLabelText('New project name')
    await fireEvent.input(input, { target: { value: 'example-workspace' } })
    await fireEvent.keyDown(input, { key: 'Enter' })

    expect(await screen.findByRole('heading', { name: 'Sign in to Kata' })).not.toBeNull()
    expect(sessionStorage.getItem('kata.web.session.v1')).toBeNull()
    expect(
      fetcher.mock.calls.some(
        ([value, options]) =>
          (value instanceof Request ? value.method : options?.method) === 'POST',
      ),
    ).toBe(true)
  })

  describe('Add repository', () => {
    const linkedProject = {
      id: 9,
      uid: '01J00000000000000000000009',
      name: 'example-repo',
      metadata: {},
      revision: 1,
      created_at: '2026-08-01T09:00:00.000Z',
    }

    function stubLocalDaemon(
      link: (request: Request) => Response | Promise<Response>,
      options: { direct?: boolean; linkingAllowed?: boolean; rosterStatus?: number } = {},
    ) {
      history.replaceState(null, '', `/kata?view=all-open${options.direct ? '#direct=1' : ''}`)
      sessionStorage.setItem(
        'kata.web.session.v1',
        JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
      )
      const empty = snapshot()
      empty.catalog = []
      empty.collection = []
      Object.assign(empty.capabilities, { auth_kind: 'web_local', actor_policy: 'request' })
      const requests: Request[] = []
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          const target = new URL(request.url)
          requests.push(request.clone())
          if (target.pathname === '/api/v1/ui/daemons') {
            if (options.rosterStatus !== undefined) {
              return Response.json(
                { error: { code: 'unavailable' } },
                { status: options.rosterStatus },
              )
            }
            return Response.json({
              daemons: [{ ...daemonRoster().daemons[0], local: true }],
              repository_linking_allowed: options.linkingAllowed ?? true,
            })
          }
          if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
          if (target.pathname === '/api/v1/ui/folders') {
            return Response.json(
              target.searchParams.get('path') === '/example/workspace/repo'
                ? { path: '/example/workspace/repo', parent: '/example/workspace', folders: [] }
                : {
                    path: '/example/workspace',
                    parent: '/example',
                    folders: [{ name: 'repo', path: '/example/workspace/repo' }],
                  },
            )
          }
          if (target.pathname === '/api/v1/projects' && request.method === 'POST') {
            return link(request)
          }
          if (target.pathname.endsWith('/api/v1/ui/references')) {
            return Response.json({ issues: [], labels: [], owners: [], projects: [] })
          }
          if (target.pathname.endsWith('/api/v1/ui/snapshot')) {
            return Response.json(empty, { headers: { ETag: '"snapshot-1"' } })
          }
          return Response.json({ error: { code: 'not_found' } }, { status: 404 })
        }),
      )
      return requests
    }

    async function linkFromEmptyState(): Promise<HTMLElement> {
      render(App)
      const collection = await screen.findByRole('region', { name: 'Issues' })
      await fireEvent.click(
        await within(collection).findByRole('button', { name: 'Add repository' }),
      )
      const dialog = await screen.findByRole('dialog', { name: 'Add repository' })
      await fireEvent.click(await within(dialog).findByRole('button', { name: 'repo' }))
      const link = within(dialog).getByRole<HTMLButtonElement>('button', { name: 'Link' })
      await waitFor(() => expect(link.disabled).toBe(false))
      await fireEvent.click(link)
      return dialog
    }

    it.each([false, true])(
      'posts the browsed checkout to the projects endpoint (direct: %s)',
      async (direct) => {
        const requests = stubLocalDaemon(
          () => Response.json({ project: linkedProject, alias: {}, created: true }),
          { direct },
        )

        await linkFromEmptyState()

        const init = requests.find(
          (request) => request.method === 'POST' && request.url.includes('/projects'),
        )!
        expect(new URL(init.url).pathname).toBe('/api/v1/projects')
        expect(init.headers.get('X-Kata-CSRF')).toBe('tab-csrf')
        const body = (await init.json()) as Record<string, unknown>
        expect(body.start_path).toBe('/example/workspace/repo')
        if (direct) {
          const roster = requests.find((request) => request.url.includes('/ui/daemons'))!
          expect(roster.headers.has('X-Kata-Web-Daemon')).toBe(false)
          expect(init.headers.has('X-Kata-Web-Daemon')).toBe(false)
        }
      },
    )

    it.each([
      [
        'cannot derive project name outside a workspace',
        'Pick a Git repository, or type a project name.',
      ],
      ['project name taken', 'validation: project name taken'],
    ])('shows a failed link once, in the dialog (%s)', async (detail, shown) => {
      stubLocalDaemon(() =>
        Response.json({ error: { code: 'validation', message: detail } }, { status: 400 }),
      )

      const dialog = await linkFromEmptyState()

      await waitFor(() => {
        expect(screen.getAllByRole('alert').map((alert) => alert.textContent)).toEqual([shown])
        expect(document.querySelector('.mutation-message')).toBeNull()
      })
      expect(within(dialog).getByRole('alert').textContent).toBe(shown)
    })

    it.each([
      ['the roster disallows linking', { linkingAllowed: false }],
      ['the roster requires authentication', { rosterStatus: 401 }],
    ])('hides Add repository on a direct target when %s', async (_, options) => {
      const requests = stubLocalDaemon(() => Response.json({}, { status: 500 }), {
        direct: true,
        ...options,
      })

      render(App)
      const collection = await screen.findByRole('region', { name: 'Issues' })
      await waitFor(() =>
        expect(requests.some((request) => request.url.includes('/ui/daemons'))).toBe(true),
      )
      await new Promise((resolve) => setTimeout(resolve, 0))
      await tick()

      expect(within(collection).queryByRole('button', { name: 'Add repository' })).toBeNull()
      expect(screen.getByRole('region', { name: 'Issues' })).toBe(collection)
      expect(sessionStorage.getItem('kata.web.session.v1')).not.toBeNull()
      expect(requests.some((request) => request.url.includes('/ui/proxy'))).toBe(false)
    })
  })

  it('ignores a delayed mutation 401 from superseded credentials', async () => {
    history.replaceState(null, '', '/kata#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'expired-session', csrf: 'expired-csrf' }),
    )
    let releaseMutation!: (response: Response) => void
    const mutationResponse = new Promise<Response>((resolve) => {
      releaseMutation = resolve
    })
    let markMutationRequested!: () => void
    const mutationRequested = new Promise<void>((resolve) => {
      markMutationRequested = resolve
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const target = new URL(request.url)
        if (request.method === 'POST' && target.pathname === '/api/v1/projects') {
          markMutationRequested()
          return mutationResponse
        }
        if (target.pathname === '/api/v1/ui/session/local') {
          return new Response('', { status: 404 })
        }
        return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
      }),
    )

    render(App)
    await screen.findByText('1 task')
    await fireEvent.click(await screen.findByRole('button', { name: 'New project' }))
    const input = screen.getByLabelText('New project name')
    await fireEvent.input(input, { target: { value: 'example-workspace' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await mutationRequested
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'renewed-session', csrf: 'renewed-csrf' }),
    )
    releaseMutation(
      new Response('', {
        status: 401,
        headers: { 'X-Kata-Web-Authentication': 'loopback' },
      }),
    )
    await new Promise((resolve) => setTimeout(resolve, 0))

    expect(sessionStorage.getItem('kata.web.session.v1')).toContain('renewed-session')
    expect(screen.getByRole('region', { name: 'Kata workspace' })).not.toBeNull()
  })

  it('fences browser authority when a reference request rejects the session', async () => {
    history.replaceState(null, '', '/kata?view=today')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'revoked-session', csrf: 'revoked-csrf' }),
    )
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const target = new URL(
          input instanceof Request ? input.url : String(input),
          window.location.origin,
        )
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (
          target.pathname.endsWith('/api/v1/ui/references') &&
          sessionStorage.getItem('kata.web.session.v1')?.includes('revoked-session')
        ) {
          return new Response('', {
            status: 401,
            headers: { 'X-Kata-Web-Authentication': 'login' },
          })
        }
        return new Response(JSON.stringify(snapshot()), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: '"snapshot-1"' },
        })
      }),
    )

    render(App)

    expect(await screen.findByRole('form', { name: 'Log in' })).not.toBeNull()
    expect(
      screen.queryByRole('button', { name: 'Switch Kata daemon: example-local' }),
    ).not.toBeNull()
    expect(sessionStorage.getItem('kata.web.session.v1')).toBeNull()
    expect(screen.queryByRole('region', { name: 'Kata workspace' })).toBeNull()
  })

  it('returns to the requested route after configured-origin login', async () => {
    const fetcher = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const target = new URL(
        input instanceof Request ? input.url : String(input),
        window.location.origin,
      )
      if (target.pathname === '/api/v1/ui/session/login') {
        expect(requestJSON(init?.body)).toEqual({
          token: 'example-token',
          return_path: '/kata?view=today',
        })
        return Response.json({
          session: 'new-session',
          csrf: 'new-csrf',
          return_path: '/kata?view=today',
          writable: true,
          updates: 'poll',
          actor_policy: 'identity',
        })
      }
      if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
      return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
    })
    vi.stubGlobal('fetch', fetcher)
    history.replaceState(null, '', '/kata#login=1&return_path=%2Fkata%3Fview%3Dtoday')
    render(App)

    expect(screen.getByRole('form', { name: 'Log in' })).not.toBeNull()
    expect(fetcher).not.toHaveBeenCalled()
    expect(window.location.hash).toBe('')
    await fireEvent.input(screen.getByLabelText('Token'), { target: { value: 'example-token' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Log in' }))
    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    expect(window.location.search).toBe('?view=today')
  })

  it('recovers a short issue route through complete issue authority', async () => {
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    history.replaceState(null, '', '/kata?issue=abc4')
    render(App)

    const search = screen.getAllByRole('button', { name: 'Search for abc4' })
    expect(search).toHaveLength(1)
    expect(window.location.pathname + window.location.search).toBe('/kata?issue=abc4')
    await fireEvent.click(search[0]!)
    expect(window.location.pathname).toBe('/kata')
    expect(new URLSearchParams(window.location.search).getAll('status')).toEqual(['all'])
    expect(new URLSearchParams(window.location.search).get('text')).toBe('abc4')
  })

  it('keeps All open visible while the Logbook snapshot is pending', async () => {
    history.replaceState(null, '', '/kata?view=all-open')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const snapshotViews: Array<string | null> = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const target = new URL(
          input instanceof Request ? input.url : String(input),
          window.location.origin,
        )
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (target.pathname.endsWith('/api/v1/ui/references')) {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname.endsWith('/api/v1/ui/snapshot')) {
          const view = target.searchParams.get('view')
          if (target.searchParams.get('limit') === '200') return emptyPage()
          snapshotViews.push(view)
          if (view === 'logbook') return new Promise<Response>(() => {})
          return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
        }
        throw new Error(`Unexpected request: ${target.pathname}`)
      }),
    )

    render(App)

    expect(await screen.findByRole('button', { name: /Example issue/ })).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Logbook' }))
    await waitFor(() => expect(snapshotViews).toEqual(['all-open', 'logbook']))
    expect(window.location.search).toBe('?view=logbook')
    expect(screen.getByRole('heading', { name: 'All open' })).not.toBeNull()
  })

  it('loads credential audit metadata from Settings without sending the credential route to snapshots', async () => {
    history.replaceState(null, '', '/kata?issue=01J00000000000000000000001&graph=1#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'admin-session', csrf: 'admin-csrf' }),
    )
    const snapshotViews: Array<string | null> = []
    let tokenReads = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/ui/snapshot') {
          snapshotViews.push(target.searchParams.get('view'))
          const body = snapshot()
          body.capabilities = { ...body.capabilities, token_audit_read: true }
          return Response.json(body, { headers: { ETag: `"snapshot-${snapshotViews.length}"` } })
        }
        if (target.pathname === '/api/v1/ui/references') {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname === '/api/v1/embeddings/local') return new Response('', { status: 503 })
        if (target.pathname === '/api/v1/tokens') {
          tokenReads += 1
          return Response.json({
            observed_at: '2026-09-15T12:00:00Z',
            tokens: [
              {
                id: 7,
                name: 'Build worker',
                actor: 'agent-a',
                state: 'live',
                created_at: '2026-09-14T10:00:00Z',
                last_used_at: null,
                revoked_at: null,
              },
            ],
          })
        }
        throw new Error(`Unexpected request: ${request.method} ${target.pathname}`)
      }),
    )

    render(App)
    expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Settings' }))
    await fireEvent.click(await settingsCategory('Access'))

    expect(await screen.findByText('Build worker')).not.toBeNull()
    expect(snapshotViews.length).toBeGreaterThan(0)
    expect(snapshotViews.every((view) => view === 'all-open')).toBe(true)
    expect(tokenReads).toBe(1)
    expect(window.location.search).toBe('?view=settings&section=access')

    cleanup()
    render(App)
    expect(await screen.findByRole('heading', { name: 'Tokens' })).not.toBeNull()
  })

  it.each(['false', 'absent'])(
    'replaces a Credentials address when audit access is %s',
    async (access) => {
      history.replaceState(null, '', '/kata?view=credentials#direct=1')
      sessionStorage.setItem(
        'kata.web.session.v1',
        JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
      )
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request =
            input instanceof Request
              ? input
              : new Request(new URL(String(input), window.location.origin), init)
          const path = new URL(request.url).pathname
          if (path === '/api/v1/ui/snapshot') {
            const body = snapshot()
            if (access === 'absent') Reflect.deleteProperty(body.capabilities, 'token_audit_read')
            return Response.json(body, { headers: { ETag: '"snapshot-1"' } })
          }
          if (path === '/api/v1/ui/references')
            return Response.json({ issues: [], labels: [], owners: [], projects: [] })
          throw new Error(`Unexpected request: ${request.method} ${path}`)
        }),
      )
      render(App)
      await screen.findByRole('heading', { name: 'General' })
      await waitFor(() => expect(window.location.search).toBe('?view=settings&section=appearance'))
    },
  )

  it('shows a failed team change once when the authority refresh fails', async () => {
    history.replaceState(null, '', '/kata?view=settings&section=access#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const current = snapshot()
    Object.assign(current.capabilities, { token_audit_read: true, access_admin: true })
    let submitted = false
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = requestOf(input, init)
      const path = new URL(request.url).pathname
      if (path === '/api/v1/ui/telemetry') return telemetryAccepted()
      if (path === '/api/v1/ui/daemons') return Response.json(daemonRoster())
      if (path === '/api/v1/teams' && request.method === 'POST') submitted = true
      if (submitted) return new Response('', { status: 503 })
      if (path === '/api/v1/teams') return Response.json({ teams: [] })
      if (path === '/api/v1/tokens') return Response.json({ tokens: [] })
      if (path.endsWith('/access'))
        return Response.json({ policy: { visibility: 'all', team_uids: [], revision: 1 } })
      return Response.json(current, { headers: { ETag: '"snapshot"' } })
    })
    render(App)
    await waitFor(() =>
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'New team' }).disabled).toBe(
        false,
      ),
    )
    await fireEvent.click(screen.getByRole('button', { name: 'New team' }))
    const field = screen.getByLabelText<HTMLInputElement>('New team name')
    await fireEvent.input(field, { target: { value: 'Example team' } })
    await fireEvent.submit(field.form!)
    expect(await screen.findAllByText(/write result is uncertain/)).toHaveLength(1)
    expect(submitted).toBe(true)
  })

  it('aborts and fences a delayed credential response after leaving the route', async () => {
    history.replaceState(null, '', '/kata?view=credentials#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'admin-session', csrf: 'admin-csrf' }),
    )
    let credentialRequest: Request | undefined
    let releaseCredentials!: (response: Response) => void
    const delayedCredentials = new Promise<Response>((resolve) => {
      releaseCredentials = resolve
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/ui/snapshot') {
          const body = snapshot()
          body.capabilities = { ...body.capabilities, token_audit_read: true }
          return Response.json(body, { headers: { ETag: '"snapshot"' } })
        }
        if (target.pathname === '/api/v1/ui/references') {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname === '/api/v1/tokens') {
          credentialRequest = request
          return delayedCredentials
        }
        throw new Error(`Unexpected request: ${request.method} ${target.pathname}`)
      }),
    )

    render(App)
    expect(await screen.findByRole('heading', { name: 'Tokens' })).not.toBeNull()
    await waitFor(() => expect(credentialRequest).toBeDefined())
    await fireEvent.click(screen.getByRole('button', { name: 'Scheduled' }))

    expect(credentialRequest?.signal.aborted).toBe(true)
    releaseCredentials(
      Response.json({
        observed_at: '2026-09-15T12:00:00Z',
        tokens: [
          {
            id: 99,
            name: 'Stale worker',
            actor: 'stale-agent',
            state: 'live',
            created_at: '2026-09-15T10:00:00Z',
            last_used_at: null,
            revoked_at: null,
          },
        ],
      }),
    )
    await tick()
    expect(screen.queryByText('Stale worker')).toBeNull()
  })

  it('clears credential data on forbidden refresh without retrying under different authority', async () => {
    history.replaceState(null, '', '/kata?view=credentials#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'admin-session', csrf: 'admin-csrf' }),
    )
    let tokenReads = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/ui/snapshot') {
          const body = snapshot()
          body.capabilities = { ...body.capabilities, token_audit_read: true }
          return Response.json(body, { headers: { ETag: '"snapshot"' } })
        }
        if (target.pathname === '/api/v1/ui/references') {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname === '/api/v1/teams') return Response.json({ teams: [] })
        if (target.pathname === '/api/v1/tokens') {
          tokenReads += 1
          if (tokenReads > 1) return new Response('', { status: 403 })
          return Response.json({
            observed_at: '2026-09-15T12:00:00Z',
            tokens: [
              {
                id: 7,
                name: 'Build worker',
                actor: 'agent-a',
                state: 'live',
                created_at: '2026-09-14T10:00:00Z',
                last_used_at: null,
                revoked_at: null,
              },
            ],
          })
        }
        throw new Error(`Unexpected request: ${request.method} ${target.pathname}`)
      }),
    )

    render(App)
    expect(await screen.findByText('Build worker')).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh credentials' }))

    expect((await screen.findByRole('alert')).textContent).toContain("Couldn't load credentials.")
    expect(screen.queryByText('Build worker')).toBeNull()
    expect(tokenReads).toBe(2)
    expect(sessionStorage.getItem('kata.web.session.v1')).toContain('admin-session')
  })

  it.each(['accepted', 'rejected-session'] as const)(
    'turns on search directly for a selected local daemon and handles %s',
    async (outcome) => {
      sessionStorage.setItem(
        'kata.web.session.v1',
        JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
      )
      const off = {
        provider: 'none',
        can_change: true,
        download_bytes: 289184780,
        ollama_available: false,
      }
      const posts: Request[] = []
      let statusPath: string | undefined
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          const target = new URL(request.url)
          if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
          if (target.pathname === '/api/v1/ui/daemons') {
            return Response.json({
              daemons: daemonRoster().daemons.map((daemon) => ({ ...daemon, local: true })),
            })
          }
          if (target.pathname.endsWith('/references')) {
            return Response.json({ issues: [], labels: [], owners: [], projects: [] })
          }
          if (target.pathname.endsWith('/embeddings/local')) {
            if (request.method === 'POST') {
              posts.push(request)
              return outcome === 'accepted'
                ? Response.json(
                    { ...off, can_change: false, job: { state: 'restart' } },
                    { status: 202 },
                  )
                : new Response('', { status: 401 })
            }
            statusPath = target.pathname
            return Response.json(off)
          }
          if (target.pathname.endsWith('/snapshot')) {
            return Response.json(snapshot(), {
              headers: { ETag: '"snapshot"', 'X-Kata-Web-Authentication': 'login' },
            })
          }
          throw new Error(`Unexpected request: ${request.method} ${target.pathname}`)
        }),
      )
      render(App)
      await screen.findByRole('button', { name: /Example issue/ })
      await fireEvent.click(screen.getByRole('button', { name: 'Settings' }))
      await fireEvent.click(await screen.findByRole('button', { name: 'Turn on' }))

      if (outcome === 'accepted') {
        await waitFor(() => expect(posts).toHaveLength(1))
        expect(sessionStorage.getItem('kata.web.session.v1')).toContain('tab-session')
      } else {
        await screen.findByRole('form', { name: 'Log in' })
        expect(sessionStorage.getItem('kata.web.session.v1')).toBeNull()
      }
      expect(statusPath).toBe('/api/v1/ui/proxy/api/v1/embeddings/local')
      expect(posts).toHaveLength(1)
      expect(posts[0]!.headers.get('X-Kata-Web-Daemon')).toBeNull()
      expect(posts[0]!.headers.get('X-Kata-Web-Session')).toBe('tab-session')
      expect(posts[0]!.headers.get('X-Kata-CSRF')).toBe('tab-csrf')
    },
  )

  it.each(['bootstrap', 'member'])(
    'handles an issued token after login as %s',
    async (nextAccount) => {
      history.replaceState(null, '', '/kata?view=settings&section=access#direct=1')
      sessionStorage.setItem(
        'kata.web.session.v1',
        JSON.stringify({ session: 'admin-session', csrf: 'admin-csrf' }),
      )
      let expireNextSnapshot = false
      let principal = 'bootstrap'
      let loginCount = 0
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          const path = new URL(request.url).pathname
          if (path === '/api/v1/ui/snapshot') {
            if (expireNextSnapshot) {
              expireNextSnapshot = false
              return new Response('', {
                status: 401,
                headers: { 'X-Kata-Web-Authentication': 'login' },
              })
            }
            const body = {
              ...snapshot(),
              capabilities:
                principal === 'bootstrap'
                  ? {
                      writable: false,
                      updates: 'poll',
                      actor_policy: 'request',
                      auth_kind: 'bootstrap',
                      token_audit_read: true,
                      access_admin: true,
                    }
                  : {
                      writable: true,
                      updates: 'poll',
                      actor_policy: 'identity',
                      auth_kind: 'db_token',
                      account: 'example-member',
                    },
            }
            return Response.json(body, { headers: { ETag: '"snapshot"' } })
          }
          if (path === '/api/v1/ui/session/login') {
            principal = loginCount++ === 0 ? nextAccount : 'bootstrap'
            return Response.json({
              session: 'renewed',
              csrf: 'renewed',
              return_path: '/kata?view=settings&section=access',
              writable: principal === 'member',
              updates: 'poll',
              actor_policy: principal === 'member' ? 'identity' : 'request',
            })
          }
          if (path === '/api/v1/ui/references')
            return Response.json({ issues: [], labels: [], owners: [], projects: [] })
          if (path === '/api/v1/teams') return Response.json({ teams: [] })
          if (path.endsWith('/access'))
            return Response.json({ policy: { visibility: 'all', team_uids: [], revision: 1 } })
          if (path === '/api/v1/tokens') {
            if (request.method === 'POST') {
              expireNextSnapshot = true
              return Response.json({ plaintext: 'example-secret' })
            }
            return Response.json({ observed_at: '2026-08-01T12:00:00Z', tokens: [] })
          }
          throw new Error(`Unexpected request: ${request.method} ${path}`)
        }),
      )
      render(App)
      await fireEvent.click(await screen.findByRole('button', { name: 'New token' }))
      await fireEvent.input(screen.getByLabelText('Account'), { target: { value: 'example-bot' } })
      await fireEvent.click(screen.getByRole('button', { name: 'Create' }))
      await screen.findByRole('form', { name: 'Log in' })
      await fireEvent.input(screen.getByLabelText('Token'), { target: { value: 'admin-token' } })
      await fireEvent.click(screen.getByRole('button', { name: 'Log in' }))
      if (nextAccount === 'bootstrap') {
        expect(await screen.findByText('example-secret')).not.toBeNull()
      } else {
        await screen.findByRole('heading', { name: 'General' })
        expect(screen.queryByText('example-secret')).toBeNull()
        expect(settingsCategories().queryByRole('button', { name: 'Access' })).toBeNull()
        expireNextSnapshot = true
        window.dispatchEvent(new Event('pagehide'))
        window.dispatchEvent(new Event('focus'))
        await screen.findByRole('form', { name: 'Log in' })
        principal = 'bootstrap'
        await fireEvent.input(screen.getByLabelText('Token'), { target: { value: 'admin-token' } })
        await fireEvent.click(screen.getByRole('button', { name: 'Log in' }))
        await fireEvent.click(await settingsCategory('Access'))
        await screen.findByRole('heading', { name: 'Tokens' })
        expect(screen.queryByText('example-secret')).toBeNull()
      }
    },
  )

  it('routes a credential-list 401 through the existing authentication-loss transition', async () => {
    history.replaceState(null, '', '/kata?view=credentials#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'expired-session', csrf: 'expired-csrf' }),
    )
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/ui/snapshot') {
          const body = snapshot()
          body.capabilities = { ...body.capabilities, token_audit_read: true }
          return Response.json(body, { headers: { ETag: '"snapshot"' } })
        }
        if (target.pathname === '/api/v1/ui/references') {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname === '/api/v1/tokens') {
          return new Response('', {
            status: 401,
            headers: { 'X-Kata-Web-Authentication': 'login' },
          })
        }
        throw new Error(`Unexpected request: ${request.method} ${target.pathname}`)
      }),
    )

    render(App)

    expect(await screen.findByRole('form', { name: 'Log in' })).not.toBeNull()
    expect(sessionStorage.getItem('kata.web.session.v1')).toBeNull()
  })

  it('refreshes selected project sync on the visible app cycle', async () => {
    vi.useFakeTimers()
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    let pending = 2
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const path = new URL(request.url).pathname
        if (path.endsWith('/federation/status')) {
          return Response.json({
            statuses: [
              {
                project_id: 7,
                project_uid: '01J00000000000000000000002',
                enabled: true,
                role: 'spoke',
                pending_push_count: pending,
              },
            ],
          })
        }
        if (path === '/api/v1/events/stream')
          return new Response(new ReadableStream(), {
            headers: { 'Content-Type': 'text/event-stream' },
          })
        if (path === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (path === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (path.endsWith('/references'))
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        const result = snapshot()
        result.capabilities.updates = 'sse'
        return Response.json(result, { headers: { ETag: '"snapshot"' } })
      }),
    )
    render(App)
    await vi.advanceTimersByTimeAsync(0)
    await tick()
    expect(screen.getByText('2 to sync')).not.toBeNull()
    pending = 0
    await vi.advanceTimersByTimeAsync(30_000)
    await tick()
    expect(screen.getByText('No changes to send')).not.toBeNull()
    pending = 3
    document.dispatchEvent(new Event('visibilitychange'))
    await vi.advanceTimersByTimeAsync(0)
    await tick()
    expect(screen.getByText('3 to sync')).not.toBeNull()
  })

  it('holds the live event stream only while the tab is visible', async () => {
    vi.useFakeTimers()
    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true)
    history.replaceState(null, '', '/kata?view=all-open#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const streams: Request[] = []
    let openStream: ((response: Response) => void) | undefined
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const path = new URL(request.url).pathname
        if (path === '/api/v1/events/stream') {
          streams.push(request)
          if (streams.length === 1) return new Response('', { status: 503 })
          return new Promise<Response>((resolve) => {
            openStream = resolve
          })
        }
        if (path === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (path === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (path.endsWith('/references'))
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        const result = snapshot()
        result.capabilities.updates = 'sse'
        return Response.json(result, { headers: { ETag: '"snapshot"' } })
      }),
    )
    const setHidden = async (value: boolean) => {
      hidden.mockReturnValue(value)
      document.dispatchEvent(new Event('visibilitychange'))
      await vi.advanceTimersByTimeAsync(0)
      await tick()
    }
    render(App)
    await vi.advanceTimersByTimeAsync(15_000)
    expect(streams).toHaveLength(0)

    await setHidden(false)
    expect(streams).toHaveLength(1)
    expect(screen.queryByText('Reconnecting…')).not.toBeNull()

    await setHidden(true)
    await setHidden(false)
    expect(streams).toHaveLength(2)
    expect(screen.queryByText('Reconnecting…')).not.toBeNull()

    openStream?.(
      new Response(new ReadableStream(), { headers: { 'Content-Type': 'text/event-stream' } }),
    )
    await vi.advanceTimersByTimeAsync(0)
    await tick()
    expect(screen.queryByText('Reconnecting…')).toBeNull()
    expect(streams[1]?.signal.aborted).toBe(false)

    await fireEvent(window, new Event('focus'))
    expect(streams).toHaveLength(2)

    await setHidden(true)
    expect(streams[1]?.signal.aborted).toBe(true)
  })

  it('refreshes credential metadata periodically only while the page is visible', async () => {
    vi.useFakeTimers()
    history.replaceState(null, '', '/kata?view=credentials#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'admin-session', csrf: 'admin-csrf' }),
    )
    let tokenReads = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/ui/snapshot') {
          const body = snapshot()
          body.capabilities = { ...body.capabilities, token_audit_read: true }
          return Response.json(body, { headers: { ETag: '"snapshot"' } })
        }
        if (target.pathname === '/api/v1/ui/references') {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname === '/api/v1/tokens') {
          tokenReads += 1
          return Response.json({ observed_at: '2026-09-15T12:00:00Z', tokens: [] })
        }
        throw new Error(`Unexpected request: ${request.method} ${target.pathname}`)
      }),
    )

    render(App)
    await vi.advanceTimersByTimeAsync(0)
    await tick()
    expect(tokenReads).toBe(1)

    await vi.advanceTimersByTimeAsync(30_000)
    await tick()
    expect(tokenReads).toBe(2)

    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true)
    await vi.advanceTimersByTimeAsync(30_000)
    await tick()
    expect(tokenReads).toBe(2)
    hidden.mockRestore()
  })

  it('does not let the periodic refresh abort a slow credential read', async () => {
    vi.useFakeTimers()
    history.replaceState(null, '', '/kata?view=credentials#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'admin-session', csrf: 'admin-csrf' }),
    )
    const credentialRequests: Request[] = []
    let releaseCredentials!: (response: Response) => void
    const delayedCredentials = new Promise<Response>((resolve) => {
      releaseCredentials = resolve
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/ui/snapshot') {
          const body = snapshot()
          body.capabilities = { ...body.capabilities, token_audit_read: true }
          return Response.json(body, { headers: { ETag: '"snapshot"' } })
        }
        if (target.pathname === '/api/v1/ui/references') {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname === '/api/v1/tokens') {
          credentialRequests.push(request)
          return delayedCredentials
        }
        throw new Error(`Unexpected request: ${request.method} ${target.pathname}`)
      }),
    )

    render(App)
    await vi.advanceTimersByTimeAsync(0)
    await tick()
    expect(credentialRequests).toHaveLength(1)

    await vi.advanceTimersByTimeAsync(60_000)
    await tick()
    expect(credentialRequests).toHaveLength(1)
    expect(credentialRequests[0]?.signal.aborted).toBe(false)

    releaseCredentials(Response.json({ observed_at: '2026-09-15T12:00:00Z', tokens: [] }))
  })

  it('restores daemon routes and resets the title when the workspace is hidden', async () => {
    let now = 0
    vi.spyOn(performance, 'now').mockImplementation(() => now)
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    const telemetry: Request[] = []
    history.replaceState(null, '', '/kata?view=all-open')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const local = snapshot()
    const remote = structuredClone(local)
    remote.collection[0]!.title = 'Remote issue'
    let releaseRemote!: () => void
    const remoteReleased = new Promise<void>((resolve) => (releaseRemote = resolve))
    let releaseRemoteReferences!: () => void
    const remoteReferencesReleased = new Promise<void>(
      (resolve) => (releaseRemoteReferences = resolve),
    )
    const snapshotRequests: Request[] = []
    const referenceRequests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const path = new URL(request.url).pathname
        if (path === '/api/v1/ui/telemetry') {
          const event = (await jsonRecord(request.clone())).event
          if (event === 'app_opened' || event === 'session_ended') telemetry.push(request)
          return telemetryAccepted()
        }
        if (path === '/api/v1/ui/daemons') {
          return Response.json({
            daemons: [
              ...daemonRoster().daemons,
              {
                id: 'example-remote',
                url: 'https://daemon.example',
                default: false,
                auth: 'token',
                health: 'connected',
              },
            ],
          })
        }
        if (path.endsWith('/api/v1/ui/references')) {
          referenceRequests.push(request)
          const daemon = request.headers.get('X-Kata-Web-Daemon')
          if (daemon === 'example-local') {
            await new Promise<void>((resolve) => {
              request.signal.addEventListener('abort', () => resolve(), { once: true })
            })
          }
          if (daemon === 'example-remote') await remoteReferencesReleased
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (path.endsWith('/api/v1/ui/snapshot')) {
          snapshotRequests.push(request)
          const daemon = request.headers.get('X-Kata-Web-Daemon')
          if (daemon === 'example-remote') await remoteReleased
          return Response.json(daemon === 'example-remote' ? remote : local, {
            headers: { ETag: `"${daemon ?? 'default'}-${snapshotRequests.length}"` },
          })
        }
        throw new Error(`Unexpected request: ${request.method} ${path}`)
      }),
    )

    render(App)
    expect(await screen.findByRole('button', { name: /Example issue/ })).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Scheduled' }))
    await waitFor(() => expect(window.location.search).toBe('?view=scheduled'))
    await waitFor(() => expect(document.title).toBe('Scheduled · Kata'))
    let localReference!: Request
    await waitFor(() => {
      localReference = referenceRequests.findLast(
        (request) => request.headers.get('X-Kata-Web-Daemon') === 'example-local',
      )!
      expect(localReference?.signal.aborted).toBe(false)
    })
    now = 120_000
    await fireEvent.click(screen.getByRole('button', { name: 'Switch Kata daemon: example-local' }))
    await fireEvent.click(screen.getByRole('menuitemradio', { name: /example-remote/ }))
    expect(await screen.findByRole('status', { name: 'Loading' })).not.toBeNull()
    await waitFor(() => expect(document.title).toBe('Kata'))
    expect(localReference.signal.aborted).toBe(true)
    releaseRemote()
    expect(await screen.findByRole('button', { name: /Remote issue/ })).not.toBeNull()
    await waitFor(() => {
      expect(
        referenceRequests.some(
          (request) => request.headers.get('X-Kata-Web-Daemon') === 'example-remote',
        ),
      ).toBe(true)
    })
    expect(
      snapshotRequests.some(
        (request) =>
          request.headers.get('X-Kata-Web-Daemon') === 'example-remote' &&
          new URL(request.url).searchParams.has('limit'),
      ),
    ).toBe(false)
    releaseRemoteReferences()
    expect(window.location.search).toBe('?view=all-open')
    now += 10_000
    window.dispatchEvent(new Event('pagehide'))
    await waitFor(() => expect(telemetry).toHaveLength(2))
    expect(telemetry[1]!.headers.get('X-Kata-Web-Daemon')).toBeNull()
    await expect(telemetry[1]!.json()).resolves.toMatchObject({
      properties: { duration_bucket: '1_to_5m' },
    })
    await fireEvent.click(
      screen.getByRole('button', { name: 'Switch Kata daemon: example-remote' }),
    )
    await fireEvent.click(screen.getByRole('menuitemradio', { name: /example-local/ }))
    await waitFor(() => expect(window.location.search).toBe('?view=scheduled'))
    await waitFor(() => expect(document.title).toBe('Scheduled · Kata'))
    expect(snapshotRequests.map((request) => request.headers.get('X-Kata-Web-Daemon'))).toEqual(
      expect.arrayContaining(['example-local', 'example-remote']),
    )

    history.replaceState(null, '', '/kata?issue=abc4')
    await fireEvent(window, new PopStateEvent('popstate'))
    expect(screen.getByRole('heading', { name: 'Page not found', level: 1 })).not.toBeNull()
    await waitFor(() => expect(document.title).toBe('Kata'))

    history.replaceState(null, '', '/kata?view=today')
    await fireEvent(window, new PopStateEvent('popstate'))
    await waitFor(() => expect(document.title).toBe('Today · Kata'))
    window.dispatchEvent(new Event('kata:versionMismatch'))
    expect(
      await screen.findByRole('heading', { name: 'Kata was updated', level: 1 }),
    ).not.toBeNull()
    await waitFor(() => expect(document.title).toBe('Kata'))
  })

  it.each(['automatic', 'manual'])(
    'keeps the daemon after %s sign-in and reload',
    async (signIn) => {
      history.replaceState(null, '', '/kata?view=all-open')
      sessionStorage.setItem(
        'kata.web.session.v1',
        JSON.stringify({ session: 'expired-session', csrf: 'expired-csrf' }),
      )
      const local = snapshot()
      const remote = structuredClone(local)
      remote.collection[0]!.title = 'Remote issue'
      let signedIn = false
      let refuseSession = signIn === 'manual'
      const snapshotDaemons: Array<string | null> = []
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request =
            input instanceof Request
              ? input
              : new Request(new URL(String(input), window.location.origin), init)
          const path = new URL(request.url).pathname
          if (path === '/api/v1/ui/daemons') {
            return Response.json({
              daemons: [
                ...daemonRoster().daemons,
                {
                  id: 'example-remote',
                  url: 'https://daemon.example',
                  default: false,
                  auth: 'token',
                  health: 'connected',
                },
              ],
            })
          }
          if (path === '/api/v1/ui/session/local') {
            if (refuseSession) {
              refuseSession = false
              return new Response('', { status: 404 })
            }
            signedIn = true
            return Response.json({
              session: 'renewed-session',
              csrf: 'renewed-csrf',
              return_path: '/kata?view=all-open',
              writable: true,
              updates: 'poll',
              actor_policy: 'identity',
            })
          }
          if (path.endsWith('/api/v1/ui/references')) {
            return Response.json({ issues: [], labels: [], owners: [], projects: [] })
          }
          if (path.endsWith('/api/v1/ui/snapshot')) {
            const daemon = request.headers.get('X-Kata-Web-Daemon')
            snapshotDaemons.push(daemon)
            if (daemon === 'example-remote' && !signedIn) {
              return new Response('', {
                status: 401,
                headers: { 'X-Kata-Web-Authentication': 'loopback' },
              })
            }
            return Response.json(daemon === 'example-remote' ? remote : local, {
              headers: { ETag: `"${daemon ?? 'default'}-${snapshotDaemons.length}"` },
            })
          }
          throw new Error(`Unexpected request: ${request.method} ${path}`)
        }),
      )

      render(App)
      expect(await screen.findByRole('button', { name: /Example issue/ })).not.toBeNull()
      await fireEvent.click(
        screen.getByRole('button', { name: 'Switch Kata daemon: example-local' }),
      )
      await fireEvent.click(screen.getByRole('menuitemradio', { name: /example-remote/ }))

      if (signIn === 'manual') {
        const button = await screen.findByRole('button', { name: 'Sign in' })
        expect(sessionStorage.getItem('kata.web.daemon.v1')).toBe('example-remote')
        await fireEvent.click(button)
      }
      expect(await screen.findByRole('button', { name: /Remote issue/ })).not.toBeNull()
      expect(
        screen.getByRole('button', { name: 'Switch Kata daemon: example-remote' }),
      ).not.toBeNull()
      expect(snapshotDaemons.at(-1)).toBe('example-remote')
      await waitFor(() =>
        expect(sessionStorage.getItem('kata.web.daemon.v1')).toBe('example-remote'),
      )

      cleanup()
      render(App)
      expect(await screen.findByRole('button', { name: /Remote issue/ })).not.toBeNull()
    },
  )

  it.each([
    ['follows a changed default on reload', false],
    ['keeps the chosen daemon through a temporary upgrade requirement', true],
  ] as const)('%s', async (_, chosen) => {
    const roster = daemonRoster()
    const remote = {
      ...roster.daemons[0]!,
      id: 'example-remote',
      url: 'https://daemon.example',
      default: false,
      health: chosen ? 'upgrade_required' : 'connected',
    }
    roster.daemons.push(remote)
    if (chosen) sessionStorage.setItem('kata.web.daemon.v1', remote.id)
    stubShortLink(shortLinkResolved, roster)
    render(App)
    expect(
      await screen.findByRole('button', { name: 'Switch Kata daemon: example-local' }),
    ).not.toBeNull()

    cleanup()
    remote.health = 'connected'
    remote.default = !chosen
    roster.daemons[0]!.default = chosen
    render(App)
    expect(
      await screen.findByRole('button', { name: 'Switch Kata daemon: example-remote' }),
    ).not.toBeNull()
  })

  it('offers daemon switching when the default snapshot is unavailable', async () => {
    vi.useFakeTimers()
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const path = new URL(request.url).pathname
        if (path === '/api/v1/ui/daemons') {
          return Response.json({
            daemons: [
              {
                id: 'example-local',
                url: '',
                default: true,
                auth: 'none',
                health: 'down',
              },
              {
                id: 'example-remote',
                url: 'https://daemon.example',
                default: false,
                auth: 'token',
                health: 'connected',
              },
            ],
          })
        }
        if (path.endsWith('/api/v1/ui/references')) {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (path.endsWith('/api/v1/ui/snapshot')) {
          if (request.headers.get('X-Kata-Web-Daemon') === 'example-remote') {
            return Response.json(snapshot(), { headers: { ETag: '"remote-snapshot"' } })
          }
          return new Response('{"error":{"code":"daemon_unreachable"}}', { status: 502 })
        }
        throw new Error(`Unexpected request: ${request.method} ${path}`)
      }),
    )

    render(App)

    await vi.advanceTimersByTimeAsync(7000)
    await tick()
    expect(screen.getByRole('alert').textContent).toContain("Couldn't load workspace")
    await fireEvent.click(screen.getByRole('button', { name: 'Switch Kata daemon: example-local' }))
    await fireEvent.click(screen.getByRole('menuitemradio', { name: /example-remote/ }))
    await vi.advanceTimersByTimeAsync(0)
    await tick()
    expect(screen.getByRole('region', { name: 'Kata workspace' })).not.toBeNull()
  })

  it.each(['success', 'creation refusal', 'designation retry', 'conflict', 'event overlap'])(
    'creates the Inbox from the first task saved in the empty Inbox: %s',
    async (outcome) => {
      history.replaceState(null, '', '/kata#direct=1')
      sessionStorage.setItem(
        'kata.web.session.v1',
        JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
      )
      const created = snapshot()
      const task = { ...created.collection[0]!, title: 'Book flights' }
      created.collection = []
      created.catalog[0]!.project.revision = 1
      if (outcome === 'event overlap') created.capabilities.updates = 'sse'
      const empty = { ...created, catalog: [] }
      let accepted: typeof created = empty
      const requests: Request[] = []
      let recoveryReads = 0
      let designationRefused = false
      let projectExists = false
      let stream: ReadableStreamDefaultController<Uint8Array> | undefined
      let finishCreation: (() => void) | undefined
      let release: (() => void) | undefined
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          requests.push(request)
          const path = new URL(request.url).pathname
          if (path === '/api/v1/events/stream')
            return new Response(
              new ReadableStream({
                start(controller) {
                  stream = controller
                  request.signal.addEventListener('abort', () => controller.close(), { once: true })
                },
              }),
              { headers: { 'Content-Type': 'text/event-stream' } },
            )
          if (path === '/api/v1/ui/snapshot' && finishCreation) {
            const complete = finishCreation
            finishCreation = undefined
            complete()
            return new Promise<Response>((resolve) => {
              release = () => resolve(Response.json(created))
            })
          }
          if (request.method === 'POST' && path === '/api/v1/projects') {
            if (outcome === 'creation refusal')
              return Response.json(
                { error: { code: 'validation', message: 'Project creation refused' } },
                { status: 422 },
              )
            accepted = created
            const response = Response.json({
              created: !projectExists,
              project: created.catalog[0]!.project,
            })
            projectExists = true
            if (outcome === 'event overlap') {
              stream!.enqueue(
                new TextEncoder().encode('id: 13\nevent: project.created\ndata: {}\n\n'),
              )
              return new Promise<Response>((resolve) => (finishCreation = () => resolve(response)))
            }
            return response
          }
          if (request.method === 'POST' && path === '/api/v1/projects/7/metadata') {
            if (
              (outcome === 'designation retry' || outcome === 'conflict') &&
              !designationRefused
            ) {
              designationRefused = true
              return Response.json(
                {
                  error: {
                    code: outcome === 'conflict' ? 'revision_conflict' : 'validation',
                    message: 'Inbox designation refused',
                  },
                },
                { status: outcome === 'conflict' ? 412 : 422 },
              )
            }
            created.catalog[0]!.project.metadata.role = 'inbox'
            created.catalog[0]!.project.revision = 2
            return Response.json({ changed: true, project: created.catalog[0]!.project })
          }
          if (request.method === 'POST' && path === '/api/v1/projects/7/issues') {
            created.collection = [task]
            return Response.json({ issue: task, changed: true })
          }
          if (designationRefused && path === '/api/v1/ui/snapshot') recoveryReads += 1
          return new Response(JSON.stringify(accepted), {
            status: 200,
            headers: { 'Content-Type': 'application/json', ETag: `"snapshot-${requests.length}"` },
          })
        }),
      )
      render(App)
      const input = await screen.findByRole('textbox', { name: 'Quick capture' })
      await fireEvent.input(input, { target: { value: 'Book flights' } })
      await fireEvent.keyDown(input, { key: 'Enter' })
      if (
        outcome === 'creation refusal' ||
        outcome === 'designation retry' ||
        outcome === 'conflict'
      ) {
        await waitFor(() => {
          expect(
            requests.some(
              (request) =>
                request.method === 'POST' && new URL(request.url).pathname === '/api/v1/projects',
            ),
          ).toBe(true)
          expect((input as HTMLInputElement).disabled).toBe(false)
        })
        if (outcome === 'creation refusal') {
          expect(
            requests.some((request) => new URL(request.url).pathname.endsWith('/metadata')),
          ).toBe(false)
          return
        }
        expect(await screen.findByRole('button', { name: /example-project/ })).not.toBeNull()
        await waitFor(() => expect((input as HTMLInputElement).disabled).toBe(false))
        expect(recoveryReads).toBe(1)
        if (outcome !== 'conflict') await fireEvent.keyDown(input, { key: 'Enter' })
      }
      const posted = (path: string) =>
        requests.findLast(
          (request) => request.method === 'POST' && new URL(request.url).pathname === path,
        )
      await waitFor(() => expect(posted('/api/v1/projects/7/metadata')).toBeDefined())
      const designation = posted('/api/v1/projects/7/metadata')!
      expect(await designation.json()).toEqual({ actor: 'kata-web', patch: { role: 'inbox' } })
      expect(designation.headers.get('If-Match')).toBe('"rev-1"')
      if (outcome === 'conflict') return
      if (outcome === 'event overlap') {
        await waitFor(() => expect(release).toBeDefined())
        release!()
      }
      expect(await screen.findByRole('button', { name: /Book flights/ })).not.toBeNull()
      expect(await posted('/api/v1/projects/7/issues')!.json()).toMatchObject({
        title: 'Book flights',
      })
    },
  )

  it('moves from Today to the Inbox field on New task with no projects and saves the first task', async () => {
    history.replaceState(null, '', '/kata?view=today#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const created = snapshot()
    const task = { ...created.collection[0]!, title: 'Book flights' }
    created.collection = []
    const empty = { ...created, catalog: [] }
    let accepted: typeof created = empty
    let release: (() => void) | undefined
    let delayed = false
    const requests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        requests.push(request)
        const url = new URL(request.url)
        const path = url.pathname
        if (
          path === '/api/v1/ui/snapshot' &&
          !delayed &&
          url.searchParams.get('view') !== 'today'
        ) {
          delayed = true
          return new Promise<Response>((resolve) => {
            release = () => resolve(Response.json(accepted, { headers: { ETag: '"inbox"' } }))
          })
        }
        if (request.method === 'POST' && path === '/api/v1/projects') {
          accepted = created
          return Response.json({ created: true, project: created.catalog[0]!.project })
        }
        if (request.method === 'POST' && path === '/api/v1/projects/7/metadata') {
          created.catalog[0]!.project.metadata.role = 'inbox'
          created.catalog[0]!.project.revision = 3
          return Response.json({ changed: true, project: created.catalog[0]!.project })
        }
        if (request.method === 'POST' && path === '/api/v1/projects/7/issues') {
          created.collection = [task]
          return Response.json({ issue: task, changed: true })
        }
        return Response.json(accepted, { headers: { ETag: `"snapshot-${requests.length}"` } })
      }),
    )
    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'New task' }))
    await waitFor(() => expect(release).toBeDefined())
    release!()
    const input = await screen.findByRole('textbox', { name: 'Quick capture' })
    await waitFor(() => expect(document.activeElement).toBe(input))
    await fireEvent.input(input, { target: { value: 'Book flights' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    expect(await screen.findByRole('button', { name: /Book flights/ })).not.toBeNull()
  })

  it("shows another client's first repeating task after a remote poll", async () => {
    vi.useFakeTimers()
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    localStorage.setItem(
      'kata.web.workspace-state.v1',
      JSON.stringify({
        version: 1,
        daemons: { 'example-remote': `/kata?scope=${snapshot().catalog[0]!.project.uid}` },
      }),
    )
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const initial = snapshot()
    const updated = { ...snapshot(), cursor: initial.cursor + 1 }
    let changed = false
    let reads = 0
    let updatedSnapshotReads = 0
    const recurrenceDaemons: Array<string | null> = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const path = new URL(request.url).pathname
        if (path.endsWith('/recurrences')) {
          reads++
          recurrenceDaemons.push(request.headers.get('X-Kata-Web-Daemon'))
          return Response.json({
            recurrences: changed
              ? [
                  {
                    id: 1,
                    uid: 'recurrence-1',
                    project_id: 7,
                    rrule: 'FREQ=WEEKLY',
                    dtstart: '2026-11-22',
                    timezone: 'UTC',
                    template_title: 'Weekly task',
                    template_body: '',
                    template_labels: [],
                    template_metadata: {},
                    next_occurrence_key: '2026-11-29',
                    author: 'user-a',
                    revision: 1,
                    created_at: '2026-11-22T12:00:00.000Z',
                    updated_at: '2026-11-22T12:00:00.000Z',
                  },
                ]
              : [],
            fetched_at: '2026-11-22T12:00:00.000Z',
          })
        }
        if (path.endsWith('/references')) return Response.json({ statuses: [] })
        if (path === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (path === '/api/v1/ui/daemons')
          return Response.json({
            daemons: [
              ...daemonRoster().daemons,
              {
                id: 'example-remote',
                url: 'https://daemon.example',
                default: false,
                auth: 'token',
                health: 'connected',
              },
            ],
          })
        if (
          path.endsWith('/api/v1/ui/snapshot') &&
          changed &&
          request.headers.get('X-Kata-Web-Daemon') === 'example-remote'
        )
          updatedSnapshotReads++
        return Response.json(changed ? updated : initial, {
          headers: { ETag: changed ? '"snapshot-2"' : '"snapshot-1"' },
        })
      }),
    )
    render(App)
    await vi.advanceTimersByTimeAsync(0)
    await fireEvent.click(screen.getByRole('button', { name: 'Switch Kata daemon: example-local' }))
    await fireEvent.click(screen.getByRole('menuitemradio', { name: /example-remote/ }))
    await vi.advanceTimersByTimeAsync(0)
    expect(reads).toBeGreaterThan(0)
    expect(screen.queryByRole('button', { name: /repeating task/ })).toBeNull()

    const previousReads = reads
    changed = true
    await vi.advanceTimersByTimeAsync(15_001)
    await tick()
    expect(updatedSnapshotReads).toBeGreaterThan(0)
    expect(screen.getByRole('button', { name: '↻ 1 repeating task' })).not.toBeNull()
    expect(reads).toBeGreaterThan(previousReads)
    expect(recurrenceDaemons.at(-1)).toBe('example-remote')
  })

  it('adds a board card to the Open column of the project', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    const requests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        requests.push(request)
        if (request.method === 'POST' && request.url.endsWith('/api/v1/projects/7/issues')) {
          return new Response(JSON.stringify({ issue: accepted.collection[0], changed: true }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        }
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: `"snapshot-${requests.length}"` },
        })
      }),
    )

    render(App)

    await fireEvent.click(await screen.findByRole('button', { name: 'Add card to Open' }))
    const input = screen.getByRole('textbox', { name: 'New card in Open' })
    await fireEvent.input(input, { target: { value: 'Write the board docs' } })
    await fireEvent.keyDown(input, { key: 'Enter' })

    const create = await waitFor(() => {
      const found = requests.find(
        (request) => request.method === 'POST' && request.url.endsWith('/api/v1/projects/7/issues'),
      )
      expect(found).toBeDefined()
      return found!
    })
    // Identity-mode authority attributes the write itself, so no actor is sent.
    expect(await create.json()).toEqual({ title: 'Write the board docs' })
    expect(create.headers.get('Idempotency-Key')).toBeTruthy()
  })

  it('retries a refused board card with force_new under the same key', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    const creates: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        if (request.method === 'POST' && request.url.endsWith('/api/v1/projects/7/issues')) {
          creates.push(request.clone())
          if (creates.length === 1) {
            return Response.json(
              {
                error: {
                  code: 'duplicate_candidates',
                  detail: '1 existing issue matches',
                  data: { candidates: [{ uid: 'u1', short_id: 'k-1', title: 'Buy milk' }] },
                },
              },
              { status: 409 },
            )
          }
          return new Response(JSON.stringify({ issue: accepted.collection[0], changed: true }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        }
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: '"snapshot"' },
        })
      }),
    )
    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Add card to Open' }))
    const input = screen.getByRole('textbox', { name: 'New card in Open' })
    await fireEvent.input(input, { target: { value: 'Buy milk' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await screen.findByRole('link', { name: /k-1\s+Buy milk/ })
    expect(screen.queryByText(/duplicate_candidates/)).toBeNull()
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(creates).toHaveLength(2))
    expect(await creates[0]!.json()).toEqual({ title: 'Buy milk' })
    expect(await creates[1]!.json()).toEqual({ title: 'Buy milk', force_new: true })
    expect(creates[1]!.headers.get('Idempotency-Key')).toBe(
      creates[0]!.headers.get('Idempotency-Key'),
    )
  })

  it('retries a refused duplicate with force_new under the same key', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    const requests: Request[] = []
    let creates = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        requests.push(request)
        if (request.method === 'POST' && request.url.endsWith('/api/v1/projects/7/issues')) {
          if (++creates === 1) {
            return Response.json(
              {
                error: {
                  code: 'duplicate_candidates',
                  detail: '1 existing issue matches',
                  data: { candidates: [{ uid: 'u1', short_id: 'k-1', title: 'Buy milk' }] },
                },
              },
              { status: 409 },
            )
          }
          return new Response(JSON.stringify({ issue: accepted.collection[0], changed: true }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        }
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: `"snapshot-${requests.length}"` },
        })
      }),
    )
    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'New task' }))
    const dialog = screen.getByRole('dialog', { name: 'New task' })
    await fireEvent.input(within(dialog).getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Buy milk' },
    })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Add' }))
    expect(await within(dialog).findByRole('link', { name: /k-1\s+Buy milk/ })).toBeTruthy()
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Add' }))
    const retries = await waitFor(() => {
      const found = requests.filter(
        (request) => request.method === 'POST' && request.url.endsWith('/api/v1/projects/7/issues'),
      )
      expect(found).toHaveLength(2)
      return found
    })
    expect(await retries[0]!.json()).toEqual({ title: 'Buy milk' })
    expect(await retries[1]!.json()).toEqual({ title: 'Buy milk', force_new: true })
    expect(retries[0]!.headers.get('Idempotency-Key')).toBeTruthy()
    expect(retries[1]!.headers.get('Idempotency-Key')).toBe(
      retries[0]!.headers.get('Idempotency-Key'),
    )
  })

  it('clears attention and claims a card moved from Needs attention to In progress', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    accepted.collection[0]!.metadata = {
      'work.attention': 'needs-human',
      'work.attention_msg': 'Pick a design',
    }
    const issuePath = '/api/v1/projects/7/issues/01J00000000000000000000001'
    const requests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        requests.push(request)
        if (request.method === 'POST' && request.url.includes(issuePath)) {
          return new Response(JSON.stringify({ issue: accepted.collection[0], changed: true }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        }
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: `"snapshot-${requests.length}"` },
        })
      }),
    )

    render(App)

    const card = await screen.findByRole('button', { name: 'Example issue' })
    await fireEvent.keyDown(card, { key: 'ArrowLeft', altKey: true })

    const writes = await waitFor(() => {
      const found = requests.filter(
        (request) => request.method === 'POST' && request.url.includes(issuePath),
      )
      expect(found).toHaveLength(2)
      return found
    })
    expect(new URL(writes[0]!.url).pathname).toBe(`${issuePath}/metadata`)
    expect(await writes[0]!.json()).toEqual({
      patch: { 'work.attention': 'ok', 'work.attention_msg': null },
    })
    // Clearing applies only to the issue as the board showed it.
    expect(writes[0]!.headers.get('If-Match')).toBe('"rev-1"')
    expect(new URL(writes[1]!.url).pathname).toBe(`${issuePath}/actions/claim`)
  })

  function boardWithFoldedParent() {
    const data = snapshot()
    const child = data.collection[0]!
    const parent = {
      ...child,
      id: 2,
      uid: '01J00000000000000000000003',
      short_id: 'p1',
      qualified_id: 'example-project#p1',
      title: 'Parent',
    }
    data.collection.push(parent)
    const link = {
      id: 1,
      from_issue_id: child.id,
      from_issue_uid: child.uid,
      from_qualified_id: child.qualified_id,
      from_status: child.status,
      to_issue_id: parent.id,
      to_issue_uid: parent.uid,
      to_qualified_id: parent.qualified_id,
      to_status: parent.status,
      type: 'parent',
      author: child.author,
      created_at: child.created_at,
    }
    localStorage.setItem(
      preferencesStorageKey,
      JSON.stringify({ collapsedBoardParents: [parent.uid] }),
    )
    return { data: { ...data, collection_links: [link] }, child }
  }

  it('shows matching subtasks when the board URL selects multiple statuses', async () => {
    history.replaceState(
      null,
      '',
      '/kata?scope=01J00000000000000000000002&layout=board&status=ready&status=closed#direct=1',
    )
    const { data, child } = boardWithFoldedParent()
    vi.stubGlobal('fetch', async () => Response.json(data))

    render(App)
    await screen.findByRole('button', { name: 'Parent' })
    expect(screen.queryByRole('button', { name: child.title })).toBeTruthy()
    expect(screen.queryByRole('button', { name: /^(Show|Hide) subtasks of/ })).toBeNull()
  })

  it('shows a subtask in Open when clearing attention succeeds but claiming fails', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const { data, child } = boardWithFoldedParent()
    child.metadata = { 'work.attention': 'needs-human' }
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = requestOf(input, init)
      if (request.method === 'POST' && request.url.endsWith('/metadata')) {
        child.metadata = { 'work.attention': 'ok' }
        child.revision++
        data.cursor++
        return Response.json({ issue: child, changed: true })
      }
      if (request.url.endsWith('/actions/claim')) {
        return Response.json(
          { error: { code: 'conflict', message: 'Claim refused' } },
          { status: 409 },
        )
      }
      return Response.json(data, { headers: { ETag: `"snapshot-${data.cursor}"` } })
    })

    render(App)
    const card = await screen.findByRole('button', { name: child.title })
    await fireEvent.keyDown(card, { key: 'ArrowLeft', altKey: true })
    await screen.findByText('Could not finish moving Example issue.')
    expect(
      screen
        .queryByRole('button', { name: child.title })
        ?.closest('[data-column]')
        ?.getAttribute('data-column'),
    ).toBe('open')
  })

  it('reopens a Done card before clearing its old signals, guarded', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    Object.assign(accepted.collection[0]!, {
      status: 'closed',
      closed_at: '2026-01-02T00:00:00Z',
      metadata: { 'work.attention': 'needs-human' },
    })
    const issuePath = '/api/v1/projects/7/issues/01J00000000000000000000001'
    const requests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        requests.push(request)
        if (request.method === 'POST' && request.url.includes(issuePath)) {
          return new Response(JSON.stringify({ issue: accepted.collection[0], changed: true }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        }
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: `"snapshot-${requests.length}"` },
        })
      }),
    )

    render(App)

    const card = await screen.findByRole('button', { name: 'Example issue' })
    await fireEvent.keyDown(card, { key: 'ArrowLeft', altKey: true })

    const writes = await waitFor(() => {
      const found = requests.filter(
        (request) => request.method === 'POST' && request.url.includes(issuePath),
      )
      expect(found).toHaveLength(3)
      return found
    })
    expect(writes.map((write) => new URL(write.url).pathname)).toEqual([
      `${issuePath}/actions/reopen`,
      `${issuePath}/metadata`,
      `${issuePath}/actions/claim`,
    ])
    expect(writes[0]!.headers.get('If-Match')).toBe('"rev-1"')
    expect(writes[1]!.headers.get('If-Match')).not.toBeNull()
  })

  it("keeps a Done card's signals when the daemon refuses its reopen", async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    Object.assign(accepted.collection[0]!, {
      status: 'closed',
      closed_at: '2026-01-02T00:00:00Z',
      metadata: { 'work.attention': 'needs-human' },
    })
    const issuePath = '/api/v1/projects/7/issues/01J00000000000000000000001'
    const requests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        requests.push(request)
        if (request.method === 'POST' && request.url.endsWith(`${issuePath}/actions/reopen`)) {
          return new Response(JSON.stringify({ error: { code: 'conflict', message: 'refused' } }), {
            status: 409,
            headers: { 'Content-Type': 'application/json' },
          })
        }
        if (request.method === 'POST' && request.url.includes(issuePath)) {
          return new Response(JSON.stringify({ issue: accepted.collection[0], changed: true }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        }
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: `"snapshot-${requests.length}"` },
        })
      }),
    )

    render(App)

    const card = await screen.findByRole('button', { name: 'Example issue' })
    await fireEvent.keyDown(card, { key: 'ArrowLeft', altKey: true })

    await waitFor(() =>
      expect(requests.some((request) => request.url.endsWith(`${issuePath}/actions/reopen`))).toBe(
        true,
      ),
    )
    // The refused reopen stops the move before any clear is sent.
    await new Promise((resolve) => setTimeout(resolve, 50))
    expect(
      requests
        .filter((request) => request.method === 'POST' && request.url.includes(issuePath))
        .map((request) => new URL(request.url).pathname),
    ).toEqual([`${issuePath}/actions/reopen`])
  })

  // A board with one owned card, whose Ask… requests go to the given handler.
  async function askFromBoard(
    respond: (body: Record<string, unknown>) => Response,
  ): Promise<{ bodies: Record<string, unknown>[] }> {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    Object.assign(accepted.collection[0]!, { owner: 'agent-a' })
    const bodies: Record<string, unknown>[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        if (request.method === 'POST' && request.url.endsWith('/notifications')) {
          const body = (await request.json()) as Record<string, unknown>
          bodies.push(body)
          return respond(body)
        }
        return Response.json(accepted, { headers: { ETag: '"snapshot-1"' } })
      }),
    )
    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Actions for Example issue' }))
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Ask agent-a…' }))
    const dialog = screen.getByRole('dialog', { name: 'Ask agent-a' })
    await fireEvent.input(within(dialog).getByRole('textbox', { name: 'Message' }), {
      target: { value: 'Is this ready?' },
    })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Send request' }))
    return { bodies }
  }

  const notified = () =>
    Response.json({ issue: snapshot().collection[0], changed: true }, { status: 200 })

  it('asks without replacing an unread request the recipient already holds', async () => {
    const { bodies } = await askFromBoard(notified)

    await waitFor(() => expect(bodies).toHaveLength(1))
    await screen.findByText('Asked agent-a about Example issue.')
    // replace:false also keeps the browser as the sender on a push-enabled spoke.
    expect(bodies[0]).toMatchObject({ to: 'agent-a', message: 'Is this ready?', replace: false })
  })

  it('asks an older daemon to be upgraded rather than replacing an unread request', async () => {
    // Exactly how kata v0.24.0 (API 0.71.0) answers a request carrying replace.
    const { bodies } = await askFromBoard(() =>
      Response.json(
        {
          status: 400,
          error: { code: 'validation', message: 'validation failed: replace: unexpected property' },
        },
        { status: 400 },
      ),
    )

    const dialog = screen.getByRole('dialog', { name: 'Ask agent-a' })
    const alert = await within(dialog).findByRole('alert')
    expect(alert.textContent).toContain(
      'Upgrade the selected daemon to send requests from the board.',
    )
    // A retry without replace would overwrite the recipient's unread request there.
    expect(bodies).toHaveLength(1)
    expect(within(dialog).getByRole('textbox', { name: 'Message' })).toHaveProperty(
      'value',
      'Is this ready?',
    )
  })

  it('says when the recipient already holds an unread request', async () => {
    await askFromBoard(() =>
      Response.json(
        {
          status: 409,
          error: {
            code: 'notification_held',
            message: 'agent-a already holds a request from user-b',
          },
        },
        { status: 409 },
      ),
    )

    const dialog = screen.getByRole('dialog', { name: 'Ask agent-a' })
    const alert = await within(dialog).findByRole('alert')
    expect(alert.textContent).toContain('agent-a already holds a request from user-b')
  })

  it('shows why the daemon refused a board Ask inside the dialog', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    Object.assign(accepted.collection[0]!, { owner: 'agent-a' })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        if (request.method === 'POST' && request.url.endsWith('/notifications')) {
          return new Response(
            JSON.stringify({
              status: 400,
              detail: 'message must be nonblank valid UTF-8 and at most 1024 bytes',
              code: 'validation',
            }),
            { status: 400, headers: { 'Content-Type': 'application/problem+json' } },
          )
        }
        return Response.json(accepted, { headers: { ETag: '"snapshot-1"' } })
      }),
    )

    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Actions for Example issue' }))
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Ask agent-a…' }))
    const dialog = screen.getByRole('dialog', { name: 'Ask agent-a' })
    await fireEvent.input(within(dialog).getByRole('textbox', { name: 'Message' }), {
      target: { value: 'Is this ready?' },
    })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Send request' }))

    const alert = await within(dialog).findByRole('alert')
    expect(alert.textContent).toContain('at most 1024 bytes')
  })

  it('closes a board card only if it is still the revision the board showed', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    Object.assign(accepted.collection[0]!, { owner: 'agent-a' })
    const issuePath = '/api/v1/projects/7/issues/01J00000000000000000000001'
    const writes: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        if (request.method !== 'GET' && request.url.includes(issuePath)) {
          writes.push(request.clone())
          return Response.json({
            issue: { ...accepted.collection[0], status: 'closed' },
            changed: true,
          })
        }
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: `"snapshot-${writes.length}"` },
        })
      }),
    )

    render(App)

    const card = await screen.findByRole('button', { name: 'Example issue' })
    await fireEvent.keyDown(card, { key: 'ArrowRight', altKey: true })
    const dialog = await screen.findByRole('dialog', { name: 'Complete task' })
    await fireEvent.input(within(dialog).getByRole('textbox', { name: 'Evidence value' }), {
      target: { value: 'make test' },
    })
    await fireEvent.input(within(dialog).getByRole('textbox', { name: /Completion note/ }), {
      target: { value: 'Finished the parser and its tests; the suite passes.' },
    })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Complete' }))

    await waitFor(() => expect(writes).toHaveLength(1))
    expect(new URL(writes[0]!.url).pathname).toBe(`${issuePath}/actions/close`)
    expect(writes[0]!.headers.get('If-Match')).toBe('"rev-1"')
    // The daemon requires the close retry protocol whenever If-Match is sent.
    expect(await writes[0]!.json()).toMatchObject({ retry_protocol: 'close-v1' })
  })

  it('guards each step of a board move with the revision the step before returned', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    Object.assign(accepted.collection[0]!, {
      status: 'closed',
      closed_at: '2026-01-02T00:00:00Z',
      labels: ['needs-review'],
      metadata: { 'work.attention': 'needs-human' },
    })
    const issuePath = '/api/v1/projects/7/issues/01J00000000000000000000001'
    const writes: Request[] = []
    let revision = accepted.collection[0]!.revision
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        if (request.method !== 'GET' && request.url.includes(issuePath)) {
          writes.push(request)
          // Every write moves the revision on, as the daemon does.
          revision += 1
          return Response.json({ issue: { ...accepted.collection[0], revision }, changed: true })
        }
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: `"snapshot-${writes.length}"` },
        })
      }),
    )

    render(App)

    const card = await screen.findByRole('button', { name: 'Example issue' })
    await fireEvent.keyDown(card, { key: 'ArrowLeft', altKey: true })

    await waitFor(() => expect(writes).toHaveLength(4))
    expect(
      writes.map((write) => [new URL(write.url).pathname, write.headers.get('If-Match')]),
    ).toEqual([
      [`${issuePath}/actions/reopen`, '"rev-1"'],
      [`${issuePath}/metadata`, '"rev-2"'],
      [`${issuePath}/labels/needs-review`, '"rev-3"'],
      // Claim has no If-Match; the daemon refuses to take someone else's live claim.
      [`${issuePath}/actions/claim`, null],
    ])
  })

  for (const attention of ['stuck', undefined]) {
    it(`handles a noted ${attention ?? 'label-only'} review card`, async () => {
      history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
      sessionStorage.setItem(
        'kata.web.session.v1',
        JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
      )
      const accepted = snapshot()
      Object.assign(accepted.collection[0]!, {
        labels: ['needs-review'],
        metadata: {
          ...(attention ? { 'work.attention': attention } : {}),
          'work.attention_msg': 'Review the changes',
        },
      })
      const writes: string[] = []
      let metadataBody: unknown
      let revision = 1
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          if (request.method !== 'GET' && request.url.includes('/issues/')) {
            writes.push(`${request.method} ${new URL(request.url).pathname}`)
            if (request.url.endsWith('/metadata')) {
              metadataBody = await request.clone().json()
            }
            return Response.json({
              issue: { ...accepted.collection[0], revision: ++revision },
              changed: true,
            })
          }
          return Response.json(accepted, { headers: { ETag: `"snapshot-${writes.length}"` } })
        }),
      )
      render(App)
      await fireEvent.keyDown(await screen.findByRole('button', { name: 'Example issue' }), {
        key: 'ArrowLeft',
        altKey: true,
      })
      await waitFor(() => expect(writes.join(' ')).toContain('labels/needs-review'))
      expect(metadataBody).toEqual(
        attention ? { patch: { 'work.attention': 'ok', 'work.attention_msg': null } } : undefined,
      )
      expect(screen.queryByText(/Upgrade the selected daemon/)).toBeNull()
    })
  }

  it('finishes a move whose last step moves the revision by more than one', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    Object.assign(accepted.collection[0]!, { labels: ['needs-review'] })
    const issuePath = '/api/v1/projects/7/issues/01J00000000000000000000001'
    const writes: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        if (request.method !== 'GET' && request.url.includes(issuePath)) {
          writes.push(request)
          // Label removal moves the revision by one; the claim, which first
          // clears an expired assignment, moves it by two.
          const revision = request.url.endsWith('/actions/claim') ? 4 : 2
          return Response.json({ issue: { ...accepted.collection[0], revision }, changed: true })
        }
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: `"snapshot-${writes.length}"` },
        })
      }),
    )

    render(App)

    const card = await screen.findByRole('button', { name: 'Example issue' })
    await fireEvent.keyDown(card, { key: 'ArrowLeft', altKey: true })

    await waitFor(() => expect(writes).toHaveLength(2))
    expect(new URL(writes[1]!.url).pathname).toBe(`${issuePath}/actions/claim`)
    // Nothing follows the claim, so its revision is no reason to report a failed move.
    expect(
      await screen.findByText(
        'Moved Example issue to In progress and marked it handled.',
        {},
        { timeout: 5_000 },
      ),
    ).toBeTruthy()
    expect(screen.queryByText(/Could not finish moving/)).toBeNull()
  })

  it("stops a move when a step returns a revision that skips someone else's write", async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    Object.assign(accepted.collection[0]!, { owner: 'agent-a', labels: ['needs-review'] })
    const issuePath = '/api/v1/projects/7/issues/01J00000000000000000000001'
    const writes: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        if (request.method !== 'GET' && request.url.includes(issuePath)) {
          writes.push(request)
          // The label removal committed revision 2, but the issue it read back
          // already holds someone's reassignment at revision 3.
          return Response.json({
            issue: { ...accepted.collection[0], owner: 'agent-b', revision: 3 },
            changed: true,
          })
        }
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: `"snapshot-${writes.length}"` },
        })
      }),
    )

    render(App)

    const card = await screen.findByRole('button', { name: 'Example issue' })
    await fireEvent.click(await screen.findByRole('button', { name: 'Actions for Example issue' }))
    await fireEvent.click(await screen.findByRole('menuitem', { name: /move to Open/ }))

    await waitFor(() => expect(writes).toHaveLength(1))
    expect(new URL(writes[0]!.url).pathname).toBe(`${issuePath}/labels/needs-review`)
    await new Promise((resolve) => setTimeout(resolve, 50))
    // The unassign never runs: it would drop agent-b, whom the board never showed.
    expect(writes).toHaveLength(1)
    expect(card).toBeTruthy()
  })

  it('stops before claiming when the review label changed since the board showed it', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    Object.assign(accepted.collection[0]!, { labels: ['needs-review'] })
    const issuePath = '/api/v1/projects/7/issues/01J00000000000000000000001'
    const writes: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        if (request.method !== 'GET' && request.url.includes(issuePath)) {
          writes.push(request)
          // An agent removed and re-added needs-review after the board loaded.
          return new Response(
            JSON.stringify({
              status: 412,
              detail: 'issue revision is 3',
              code: 'revision_conflict',
            }),
            { status: 412, headers: { 'Content-Type': 'application/problem+json' } },
          )
        }
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: `"snapshot-${writes.length}"` },
        })
      }),
    )

    render(App)

    const card = await screen.findByRole('button', { name: 'Example issue' })
    await fireEvent.keyDown(card, { key: 'ArrowLeft', altKey: true })

    await waitFor(() => expect(writes).toHaveLength(1))
    expect(new URL(writes[0]!.url).pathname).toBe(`${issuePath}/labels/needs-review`)
    expect(writes[0]!.headers.get('If-Match')).toBe('"rev-1"')
    await new Promise((resolve) => setTimeout(resolve, 50))
    expect(writes).toHaveLength(1)
  })

  it('stops a Needs attention move when the issue changed since the board showed it', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    accepted.collection[0]!.metadata = { 'work.attention': 'needs-human' }
    const issuePath = '/api/v1/projects/7/issues/01J00000000000000000000001'
    const requests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        requests.push(request)
        if (request.method === 'POST' && request.url.endsWith(`${issuePath}/metadata`)) {
          // An agent wrote a new request after the board loaded.
          return new Response(
            JSON.stringify({
              status: 412,
              title: 'Precondition Failed',
              detail: 'issue revision changed',
              errors: [{ message: 'revision_conflict' }],
              code: 'revision_conflict',
            }),
            { status: 412, headers: { 'Content-Type': 'application/problem+json' } },
          )
        }
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: `"snapshot-${requests.length}"` },
        })
      }),
    )

    render(App)

    const card = await screen.findByRole('button', { name: 'Example issue' })
    await fireEvent.keyDown(card, { key: 'ArrowLeft', altKey: true })

    await waitFor(() =>
      expect(
        requests.some(
          (request) => request.method === 'POST' && request.url.endsWith(`${issuePath}/metadata`),
        ),
      ).toBe(true),
    )
    await waitFor(() =>
      expect(screen.getByText(/Could not finish moving Example issue/)).toBeTruthy(),
    )
    expect(requests.some((request) => request.url.endsWith(`${issuePath}/actions/claim`))).toBe(
      false,
    )
  })

  it('asks the owner of a board card through a kata notify request', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    Object.assign(accepted.collection[0]!, { owner: 'agent-a' })
    const notifyPath = '/api/v1/projects/7/issues/01J00000000000000000000001/notifications'
    const requests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        requests.push(request)
        if (request.method === 'POST' && new URL(request.url).pathname === notifyPath) {
          return new Response(JSON.stringify({ issue: accepted.collection[0], changed: true }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        }
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: `"snapshot-${requests.length}"` },
        })
      }),
    )

    render(App)

    await fireEvent.click(await screen.findByRole('button', { name: 'Actions for Example issue' }))
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Ask agent-a…' }))
    await fireEvent.input(screen.getByRole('textbox', { name: 'Message' }), {
      target: { value: 'Is the parser change ready for review?' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Send request' }))

    const notify = await waitFor(() => {
      const found = requests.find(
        (request) => request.method === 'POST' && new URL(request.url).pathname === notifyPath,
      )
      expect(found).toBeDefined()
      return found!
    })
    // Identity-mode authority attributes the request itself, so no actor is sent.
    expect(await notify.json()).toEqual({
      to: 'agent-a',
      replace: false,
      message: 'Is the parser change ready for review?',
    })
  })

  it('refreshes project rules for recurrence events while a snapshot is pending', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const live = snapshot()
    live.capabilities.updates = 'sse'
    let stream: ReadableStreamDefaultController<Uint8Array> | undefined
    let reads = 0
    let snapshotReads = 0
    let holdSnapshot = false
    let releaseSnapshot: (() => void) | undefined
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const path = new URL(request.url).pathname
        if (path === '/api/v1/events/stream')
          return new Response(
            new ReadableStream<Uint8Array>({
              start(controller) {
                stream = controller
              },
            }),
            { headers: { 'Content-Type': 'text/event-stream' } },
          )
        if (path.endsWith('/recurrences')) {
          reads++
          return Response.json({
            recurrences: [],
          })
        }
        if (path === '/api/v1/ui/references') return Response.json({ statuses: [] })
        if (path === '/api/v1/ui/snapshot') {
          snapshotReads++
          if (holdSnapshot) {
            await new Promise<void>((resolve) => (releaseSnapshot = resolve))
          }
        }
        return Response.json(live, { headers: { ETag: '"snapshot-1"' } })
      }),
    )
    render(App)
    await waitFor(() => {
      expect(stream).toBeDefined()
      expect(reads).toBeGreaterThan(0)
      expect(snapshotReads).toBeGreaterThan(1)
    })
    holdSnapshot = true
    const previousReads = reads
    stream!.enqueue(new TextEncoder().encode('event: recurrence.materialized\ndata: {}\n\n'))
    await waitFor(() => expect(reads).toBeGreaterThan(previousReads))
    await waitFor(() => expect(releaseSnapshot).toBeDefined())
    releaseSnapshot!()
  })

  it('refreshes the snapshot when daemon settings are saved', async () => {
    vi.spyOn(Intl, 'supportedValuesOf').mockReturnValue(['Europe/Paris', 'UTC'])
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const live = snapshot()
    const current = { ...live, capabilities: { ...live.capabilities, daemon_settings: true } }
    const requests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const path = new URL(request.url).pathname
        if (path.endsWith('/recurrences')) return Response.json({ recurrences: [] })
        if (path === '/api/v1/ui/references') return Response.json({ statuses: [] })
        if (path === '/api/v1/daemon/settings') {
          const timezone = request.method === 'PUT' ? 'Europe/Paris' : ''
          return Response.json({
            timezone,
            backup: { dir: '', interval: '', retain: '' },
            backup_locked: false,
          })
        }
        if (path === '/api/v1/ui/snapshot') {
          requests.push(request)
          if (request.headers.has('If-None-Match')) return new Response(null, { status: 304 })
        }
        return Response.json(current, { headers: { ETag: '"snapshot-1"' } })
      }),
    )
    render(App)
    await screen.findByRole('region', { name: 'Kata workspace' })
    await fireEvent.click(screen.getByRole('button', { name: 'Settings' }))
    await fireEvent.click(await settingsCategory('General'))
    await fireEvent.click(await screen.findByRole('button', { name: 'Time zone: Not set' }))
    await fireEvent.input(screen.getByRole('combobox', { name: 'Time zone' }), {
      target: { value: 'Europe/Paris' },
    })
    await fireEvent.mouseDown(screen.getByRole('option', { name: /Europe\/Paris/ }))
    const before = requests.length
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(requests.length).toBeGreaterThan(before))
    expect(requests.at(-1)?.headers.has('If-None-Match')).toBe(false)
  })

  it('offers Connect in the page when previewing a file finds no Docbank', async () => {
    history.replaceState(null, '', '/kata?issue=01J00000000000000000000001#direct=1')
    const base = snapshot()
    Object.assign(base.capabilities, { attachments: true, daemon_settings: true })
    const issue = {
      ...base.collection[0],
      metadata: {
        'attachment.01JB3Z6V2K8M4Q9T1X5W7Y0RNA': {
          name: 'screen.png',
          media_type: 'image/png',
          size: 12,
          docbank_version: '6f1c2e8a-2222-4222-8222-222222222222',
        },
      },
    }
    const current = {
      ...base,
      collection: [issue, ...base.collection.slice(1)],
      selected: {
        state: 'available',
        issue,
        comments: [],
        labels: [],
        links: [],
        recurrences: [],
        history: [],
      },
    }
    let put = false
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = new URL(
          input instanceof Request ? input.url : String(input),
          window.location.origin,
        ).pathname
        if (path === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (path === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (path === '/api/v1/ui/references') return Response.json({ statuses: [] })
        if (path.endsWith('/content'))
          return Response.json(
            { error: { code: 'docbank_not_configured', hint: 'run kata docbank setup' } },
            { status: 503 },
          )
        if (path === '/api/v1/daemon/settings') {
          if (init?.method === 'PUT') put = true
          return Response.json({
            timezone: '',
            backup: { dir: '', interval: '', retain: '' },
            backup_locked: false,
            docbank: {
              connected: put && init?.method !== 'PUT',
              connecting: init?.method === 'PUT',
              can_connect: true,
              vault: '/home/example/.docbank',
            },
          })
        }
        return Response.json(current, { headers: { ETag: '"snapshot-1"' } })
      }),
    )
    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Preview screen.png' }))
    const connect = await screen.findByRole('button', { name: 'Connect Docbank' })
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] })
    await fireEvent.click(connect)
    await fireEvent.click(screen.getByRole('button', { name: 'Connect and restart' }))
    await afterPolling(() => screen.queryByText('Docbank is connected. Try again.'))
    expect(put).toBe(true)
    expect(screen.queryByText(/isn't connected to Docbank/)).toBeNull()
  })

  // Connecting Docbank restarts Kata, which ends the page's session. The first
  // request to notice is the settings poll, which bypasses the daemon switcher.
  function stubDocbankRestart(authentication: 'loopback' | 'login') {
    history.replaceState(null, '', '/kata?view=settings&section=attachments#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const live = snapshot()
    const current = { ...live, capabilities: { ...live.capabilities, daemon_settings: true } }
    const vault = '/home/example/.docbank'
    let restarted = false
    const sessions: { path: string; body: Record<string, unknown> }[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const path = new URL(request.url).pathname
        if (path === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (path === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (path === '/api/v1/ui/references') return Response.json({ statuses: [] })
        if (path === '/api/v1/ui/session/local' || path === '/api/v1/ui/session/login') {
          const body = await jsonRecord(request)
          sessions.push({ path, body })
          if (path === '/api/v1/ui/session/local' && authentication !== 'loopback')
            return new Response('', { status: 404 })
          return Response.json({
            session: 'new-session',
            csrf: 'new-csrf',
            return_path: body.return_path,
            writable: true,
            updates: 'poll',
            actor_policy: 'identity',
          })
        }
        if (path === '/api/v1/daemon/settings') {
          if (restarted && request.headers.get('X-Kata-Web-Session') !== 'new-session') {
            return Response.json(
              { status: 401, error: { code: 'unauthorized', message: 'session expired' } },
              { status: 401, headers: { 'X-Kata-Web-Authentication': authentication } },
            )
          }
          if (request.method === 'PUT') restarted = true
          return Response.json({
            timezone: '',
            backup: { dir: '', interval: '', retain: '' },
            backup_locked: false,
            docbank: {
              connected: restarted && request.method !== 'PUT',
              can_connect: true,
              connecting: request.method === 'PUT',
              vault,
            },
          })
        }
        return Response.json(current, { headers: { ETag: '"snapshot-1"' } })
      }),
    )
    return sessions
  }

  // Runs the settings poll on a fake clock until the page shows what it waits for.
  async function afterPolling(find: () => HTMLElement | null): Promise<HTMLElement> {
    for (let step = 0; step < 20; step++) {
      await vi.advanceTimersByTimeAsync(500)
      const found = find()
      if (found) return found
    }
    throw new Error('The page never showed it')
  }

  it('signs in again and returns to connected Settings after Docbank restarts Kata', async () => {
    const sessions = stubDocbankRestart('loopback')
    render(App)
    const connect = await screen.findByRole('button', { name: 'Connect Docbank' })
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] })
    await fireEvent.click(connect)
    await fireEvent.click(screen.getByRole('button', { name: 'Connect and restart' }))
    await afterPolling(() => screen.queryByText('Docbank is connected.'))
    expect(sessions.map(({ path, body }) => [path, body.return_path])).toEqual([
      ['/api/v1/ui/session/local', '/kata?view=settings&section=attachments'],
    ])
    expect(screen.queryByRole('heading', { name: 'Sign in to Kata' })).toBeNull()
    expect(window.location.search).toBe('?view=settings&section=attachments')
  })

  it('asks a token user to log in again after Docbank restarts Kata', async () => {
    stubDocbankRestart('login')
    render(App)
    const connect = await screen.findByRole('button', { name: 'Connect Docbank' })
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] })
    await fireEvent.click(connect)
    await fireEvent.click(screen.getByRole('button', { name: 'Connect and restart' }))
    await afterPolling(() => screen.queryByRole('form', { name: 'Log in' }))
    vi.useRealTimers()
    await fireEvent.input(screen.getByLabelText('Token'), { target: { value: 'example-token' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Log in' }))
    expect(await screen.findByText('Docbank is connected.')).toBeTruthy()
    expect(window.location.search).toBe('?view=settings&section=attachments')
  })

  it('keeps Quick capture enabled during GitHub import and shows the issue after an event', async () => {
    const importing = Promise.withResolvers<void>()
    history.replaceState(null, '', '/kata#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const current = snapshot()
    current.capabilities.updates = 'sse'
    current.capabilities.actor_policy = 'request'
    const existing = current.catalog[0]!
    existing.project.metadata.role = 'inbox'
    const issue = current.collection[0]!
    const imported = {
      ...existing.project,
      id: 8,
      uid: '01J00000000000000000000008',
      name: 'dana/site',
      metadata: {},
    }
    issue.title = 'Imported GitHub issue'
    issue.project_id = imported.id
    issue.project_uid = imported.uid
    issue.project_name = imported.name
    current.collection = []
    let stream: ReadableStreamDefaultController<Uint8Array> | undefined
    const writes: unknown[] = []
    const snapshotViews: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const url = new URL(request.url)
        if (url.pathname === '/api/v1/events/stream')
          return new Response(
            new ReadableStream<Uint8Array>({
              start(controller) {
                stream = controller
              },
            }),
            { headers: { 'Content-Type': 'text/event-stream' } },
          )
        if (request.method === 'POST' && url.pathname === '/api/v1/ui/github-import') {
          writes.push((await request.json()) as unknown)
          await importing.promise
          current.catalog.push({
            project: imported,
            stats: { Open: 0, Closed: 0, LastEventAt: '2026-08-01T12:00:00Z' },
          })
          return Response.json({ project: imported, created: true })
        }
        if (url.pathname === '/api/v1/ui/snapshot')
          snapshotViews.push(url.searchParams.get('view') ?? '')
        return Response.json(current, { headers: { ETag: '"snapshot-1"' } })
      }),
    )
    render(App)
    const field = await screen.findByRole('textbox', { name: 'GitHub repository' })
    await waitFor(() => expect(stream).toBeDefined())
    await fireEvent.input(field, { target: { value: 'dana/site' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Bring in' }))
    await waitFor(() => expect(writes).toEqual([{ repository: 'dana/site', actor: 'kata-web' }]))
    const capture = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
    expect(capture.disabled).toBe(false)
    importing.resolve()
    current.collection = [issue]
    stream!.enqueue(new TextEncoder().encode('id: 13\nevent: issue.created\ndata: {}\n\n'))
    expect(await screen.findByText('Imported GitHub issue')).toBeTruthy()
    expect(existing.project.metadata.role).toBe('inbox')
    expect(snapshotViews.every((view) => view === 'all-open')).toBe(true)
  })

  const missingGitHubCredentials =
    'no GitHub credentials for github.com/dana/site: configure [[github_sync.app]], set KATA_GITHUB_TOKEN with [github_sync].token_host = "github.com", or run `gh auth login --hostname github.com`'

  function stubFailedImport(detail: string) {
    history.replaceState(null, '', '/kata#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const current = snapshot()
    current.capabilities.actor_policy = 'request'
    current.catalog = []
    current.collection = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const url = new URL(request.url)
        if (request.method === 'POST' && url.pathname === '/api/v1/ui/github-import')
          return Response.json({ error: { code: 'validation', message: detail } }, { status: 400 })
        if (request.method === 'POST' && url.pathname === '/api/v1/projects')
          return Response.json(
            { error: { code: 'conflict', message: 'project name taken' } },
            { status: 409 },
          )
        return Response.json(current, { headers: { ETag: '"snapshot-1"' } })
      }),
    )
  }

  async function bringIn(): Promise<void> {
    render(App)
    const field = await screen.findByRole('textbox', { name: 'GitHub repository' })
    await fireEvent.input(field, { target: { value: 'dana/site' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Bring in' }))
  }

  it.each([
    [
      missingGitHubCredentials,
      'Install GitHub CLI and run gh auth login on the computer that runs Kata, then try again. If you just installed GitHub CLI and it still fails, restart Kata.',
    ],
    ['repository not found: dana/site', 'validation: repository not found: dana/site'],
  ])('shows a failed GitHub import once, under the form (%s)', async (detail, shown) => {
    stubFailedImport(detail)
    await bringIn()
    await waitFor(() => {
      expect(screen.getAllByRole('alert').map((alert) => alert.textContent)).toEqual([shown])
      expect(document.querySelector('.mutation-message')).toBeNull()
    })
  })

  it('keeps the banner for another failed write after a failed import', async () => {
    stubFailedImport(missingGitHubCredentials)
    await bringIn()
    await screen.findByText(/Install GitHub CLI/)
    const input = await screen.findByRole('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Renew passport' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() =>
      expect(document.querySelector('.mutation-message')?.textContent).toContain(
        'conflict: project name taken',
      ),
    )
  })

  it('keeps the banner for another failed write after a successful import', async () => {
    stubFailedImport('unused')
    const otherWrites = fetch
    const importing = Promise.withResolvers<Response>()
    let snapshots = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const path = new URL(request.url).pathname
        if (path === '/api/v1/ui/github-import') return importing.promise
        if (path === '/api/v1/ui/snapshot') snapshots += 1
        return otherWrites(request)
      }),
    )
    const banner = () => document.querySelector('.mutation-message')?.textContent
    await bringIn()
    const input = await screen.findByRole('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Renew passport' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(banner()).toContain('conflict: project name taken'))
    const before = snapshots
    importing.resolve(Response.json({ created: true }))
    await waitFor(() => expect(snapshots).toBeGreaterThan(before))
    await new Promise((resolve) => setTimeout(resolve))
    expect(banner()).toContain('conflict: project name taken')
  })

  function stubFirstRunWrites({
    staleCatalog = false,
    otherInbox = false,
    failFirstIssue = false,
  } = {}) {
    history.replaceState(null, '', '/kata#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const current = snapshot()
    const project = current.catalog[0]!.project
    const issue = current.collection[0]!
    current.catalog = []
    current.collection = []
    const writes: { path: string; body: Record<string, unknown> }[] = []
    let importRefused = false
    let projectExists = false
    let issueFailed = false
    let projectsCreated = 0
    const publishCatalog = () => {
      current.catalog = [
        { project, stats: { Open: 0, Closed: 0, LastEventAt: '2026-08-01T12:00:00.000Z' } },
      ]
      if (otherInbox) {
        // Another client designates a different Inbox after this one's designation.
        current.catalog.push({
          project: { ...project, id: 8, uid: 'other-inbox', metadata: { role: 'inbox' } },
          stats: { Open: 0, Closed: 0, LastEventAt: '2026-08-01T12:00:00.000Z' },
        })
        project.metadata.role = ''
      }
    }
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const path = new URL(request.url).pathname
        if (request.method === 'POST' && path.startsWith('/api/v1/projects')) {
          const body = await jsonRecord(request)
          writes.push({ path, body })
          if (path === '/api/v1/projects') {
            if (typeof body.name !== 'string') throw new Error('Expected a project name')
            project.name = body.name
            if (!staleCatalog) publishCatalog()
            const created = !projectExists
            if (created) projectsCreated++
            projectExists = true
            return Response.json({ created, project })
          }
          if (path.endsWith('/metadata')) {
            project.metadata.role = 'inbox'
            const patched = Response.json({ changed: true, project })
            // The competing Inbox lands before the issue request is made.
            if (otherInbox) publishCatalog()
            return patched
          }
          if (path.endsWith('/imports')) {
            if (!importRefused) {
              importRefused = true
              return Response.json(
                { error: { code: 'validation', message: 'Try again' } },
                { status: 422 },
              )
            }
            if (!Array.isArray(body.items)) throw new Error('Expected lesson items')
            current.collection = body.items.map((item: unknown, index: number) => {
              if (!isRecord(item) || typeof item.title !== 'string')
                throw new Error('Expected a lesson title')
              return { ...issue, uid: `lesson-${index}`, title: item.title }
            })
            current.catalog[0]!.stats.Open = 2
            return Response.json({
              source: body.source,
              created: 2,
              updated: 0,
              unchanged: 0,
              errors: [],
              items: [],
            })
          }
          if (path.endsWith('/issues')) {
            if (typeof body.title !== 'string') throw new Error('Expected a task title')
            if (failFirstIssue && !issueFailed) {
              issueFailed = true
              return Response.json(
                { error: { code: 'validation', message: 'Try again' } },
                { status: 422 },
              )
            }
            issue.title = body.title
            if (staleCatalog) publishCatalog()
            current.collection = [issue]
            current.catalog[0]!.stats.Open = 1
            return Response.json({ issue }, { status: 201 })
          }
        }
        return Response.json(current, { headers: { ETag: '"snapshot-1"' } })
      }),
    )
    return { writes, importWasRefused: () => importRefused, projectsCreated: () => projectsCreated }
  }

  it('writes the first task from the empty Inbox', async () => {
    const { writes } = stubFirstRunWrites()
    render(App)
    const input = await screen.findByRole('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Renew passport' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(writes.length).toBe(3))
    expect(writes.map(({ path }) => path)).toEqual([
      '/api/v1/projects',
      '/api/v1/projects/7/metadata',
      '/api/v1/projects/7/issues',
    ])
    expect(writes[2]!.body.title).toBe('Renew passport')
    expect(await screen.findByText('Renew passport')).toBeTruthy()
  })

  it.each([
    { name: 'the catalog is stale', otherInbox: false },
    { name: 'the catalog is stale and another Inbox appears', otherInbox: true },
  ])('writes the first task to the project it created when $name', async ({ otherInbox }) => {
    const { writes } = stubFirstRunWrites({ staleCatalog: true, otherInbox })
    render(App)
    const input = await screen.findByRole('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Renew passport' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(writes.length).toBe(3))
    expect(writes.map(({ path }) => path)).toEqual([
      '/api/v1/projects',
      '/api/v1/projects/7/metadata',
      '/api/v1/projects/7/issues',
    ])
    expect(writes[2]!.body.title).toBe('Renew passport')
    expect(screen.queryByText('Task project is not available.')).toBeNull()
  })

  it('retries a refused first task in the same project', async () => {
    const { writes, projectsCreated } = stubFirstRunWrites({
      staleCatalog: true,
      failFirstIssue: true,
    })
    render(App)
    const input = await screen.findByRole('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Renew passport' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(writes.some(({ path }) => path.endsWith('/issues'))).toBe(true))
    await waitFor(() => expect((input as HTMLInputElement).disabled).toBe(false))
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() =>
      expect(writes.filter(({ path }) => path.endsWith('/issues'))).toHaveLength(2),
    )
    expect(projectsCreated()).toBe(1)
    const issues = writes.filter(({ path }) => path.endsWith('/issues'))
    expect(issues.map(({ path }) => path)).toEqual([
      '/api/v1/projects/7/issues',
      '/api/v1/projects/7/issues',
    ])
    expect(await screen.findByText('Renew passport')).toBeTruthy()
  })

  it('writes the first task when a live reload replaces the reload after creating the Inbox', async () => {
    const { writes } = stubFirstRunWrites()
    const respond = globalThis.fetch
    const held: (() => void)[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        if (
          new URL(request.url).pathname === '/api/v1/ui/snapshot' &&
          writes.length === 2 &&
          held.length < 2
        ) {
          await new Promise<void>((resolve, reject) => {
            held.push(resolve)
            request.signal.addEventListener('abort', () =>
              reject(new DOMException('Aborted', 'AbortError')),
            )
          })
        }
        return respond(input, init)
      }),
    )
    render(App)
    const input = await screen.findByRole('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Renew passport' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(held).toHaveLength(1))
    await fireEvent.focus(window)
    await waitFor(() => expect(held).toHaveLength(2))
    // Give the replaced reload's caller time to decide before the newer one lands.
    await new Promise((resolve) => setTimeout(resolve, 0))
    held[1]!()

    await waitFor(() => expect(writes).toHaveLength(3))
    expect(writes[2]!.path).toBe('/api/v1/projects/7/issues')
    expect(writes[2]!.body.title).toBe('Renew passport')
    expect(await screen.findByText('Renew passport')).toBeTruthy()
  })

  it('writes the first task when a reconnect queues a second reload after creating the Inbox', async () => {
    const { writes } = stubFirstRunWrites()
    const respond = globalThis.fetch
    const held: (() => void)[] = []
    const streams: ReadableStreamDefaultController<Uint8Array>[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const path = new URL(request.url).pathname
        if (path === '/api/v1/events/stream')
          return new Response(
            new ReadableStream<Uint8Array>({
              start(controller) {
                streams.push(controller)
              },
            }),
            { headers: { 'Content-Type': 'text/event-stream' } },
          )
        if (path !== '/api/v1/ui/snapshot') return respond(input, init)
        if (writes.length === 2 && held.length < 3) {
          await new Promise<void>((resolve, reject) => {
            held.push(resolve)
            request.signal.addEventListener('abort', () =>
              reject(new DOMException('Aborted', 'AbortError')),
            )
          })
        }
        const response = await respond(input, init)
        const body = (await response.json()) as ReturnType<typeof snapshot>
        body.capabilities.updates = 'sse'
        return Response.json(body, { headers: response.headers })
      }),
    )
    render(App)
    const input = await screen.findByRole('textbox', { name: 'Quick capture' })
    await waitFor(() => expect(streams).toHaveLength(1))
    await fireEvent.input(input, { target: { value: 'Renew passport' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(held).toHaveLength(1))
    // The stream drops and comes back, which asks for a full reload each time.
    streams[0]!.close()
    await waitFor(() => expect(held).toHaveLength(2))
    await waitFor(() => expect(streams).toHaveLength(2), { timeout: 5000 })
    await new Promise((resolve) => setTimeout(resolve, 0))
    held[1]!()
    await waitFor(() => expect(held).toHaveLength(3))
    await new Promise((resolve) => setTimeout(resolve, 0))
    held[2]!()

    await waitFor(() => expect(writes).toHaveLength(3))
    expect(writes[2]!.path).toBe('/api/v1/projects/7/issues')
    expect(writes[2]!.body.title).toBe('Renew passport')
    expect(await screen.findByText('Renew passport')).toBeTruthy()
  }, 15_000)

  it('retries getting started from the empty Inbox after reopening', async () => {
    const { writes, importWasRefused } = stubFirstRunWrites()
    render(App)
    await screen.findByRole('textbox', { name: 'Quick capture' })
    expect(screen.getByText('Show me around')).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    await waitFor(() => expect(importWasRefused()).toBe(true))
    cleanup()
    render(App)
    await screen.findByRole('textbox', { name: 'Quick capture' })
    expect(screen.getByText('Show me around')).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    await waitFor(() =>
      expect(writes.filter(({ path }) => path.endsWith('/imports'))).toHaveLength(2),
    )
    expect(await screen.findByText('Move a task to Today')).toBeTruthy()
    expect(await screen.findByText('Hand a task to your coding agent')).toBeTruthy()
    const timestamp = '2026-08-01T09:00:00.000Z'
    for (const attempt of writes.filter(({ path }) => path.endsWith('/imports'))) {
      expect(attempt.body).toMatchObject({ source: 'kata-web-getting-started', actor: 'kata-web' })
      expect(attempt.body.items).toEqual(
        ['move-to-today', 'hand-to-agent'].map((external_id): unknown =>
          expect.objectContaining({
            external_id,
            status: 'open',
            author: 'kata-web',
            created_at: timestamp,
            updated_at: timestamp,
          }),
        ),
      )
    }
  })

  it('keeps the Inbox unchanged and creates in the chosen project', async () => {
    history.replaceState(null, '', '/kata#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const accepted = snapshot()
    accepted.catalog[0]!.project.metadata.role = 'inbox'
    accepted.catalog.push({
      project: {
        active: true,
        id: 8,
        uid: '01J00000000000000000000008',
        name: 'example-workspace',
        metadata: { area: 'Work' },
        revision: 1,
        created_at: '2026-08-01T09:00:00.000Z',
      },
      stats: { Open: 0, Closed: 0, LastEventAt: '2026-08-01T12:00:00.000Z' },
    })
    const writes: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const path = new URL(request.url).pathname
        if (request.method === 'POST' && path.startsWith('/api/v1/projects/')) {
          writes.push(path)
          if (path.endsWith('/issues'))
            return Response.json({ issue: accepted.collection[0] }, { status: 201 })
        }
        return Response.json(accepted, { headers: { ETag: '"snapshot-1"' } })
      }),
    )
    render(App)
    await screen.findByText('1 task')
    await fireEvent.click(await screen.findByRole('button', { name: 'New task' }))
    await fireEvent.click(screen.getByRole('combobox', { name: 'Project: example-project' }))
    await fireEvent.click(screen.getByRole('option', { name: 'example-workspace' }))
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Workspace task' },
    })
    await fireEvent.click(
      within(screen.getByRole('dialog', { name: 'New task' })).getByRole('button', { name: 'Add' }),
    )
    await waitFor(() => expect(writes).toEqual(['/api/v1/projects/8/issues']))
  })

  it('loads, applies, and persists presentation preferences', async () => {
    history.replaceState(null, '', '/kata#direct=1')
    localStorage.setItem(
      preferencesStorageKey,
      JSON.stringify({
        theme: 'dark',
        columns: ['status', 'title'],
        splitDirection: 'horizontal',
        splitSize: 520,
        collapsedGroups: [],
      }),
    )
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    vi.stubGlobal(
      'fetch',
      vi.fn(
        async () =>
          new Response(JSON.stringify(snapshot()), {
            status: 200,
            headers: { 'Content-Type': 'application/json', ETag: '"snapshot-1"' },
          }),
      ),
    )

    render(App)

    expect(document.documentElement.classList.contains('dark')).toBe(true)
    await fireEvent.click(await screen.findByRole('button', { name: 'Settings' }))
    await fireEvent.click(await settingsCategory('General'))
    await fireEvent.click(await screen.findByRole('radio', { name: 'System' }))
    expect(JSON.parse(localStorage.getItem(preferencesStorageKey) ?? '{}')).toEqual(
      expect.objectContaining({ theme: 'system', splitDirection: 'horizontal', splitSize: 520 }),
    )
  })

  it('counts linked open tasks outside the filtered collection when completing a task', async () => {
    history.replaceState(
      null,
      '',
      '/kata?scope=01J00000000000000000000002&issue=01J00000000000000000000001#direct=1',
    )
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const base = snapshot()
    const link = {
      id: 1,
      from_issue_id: 1,
      from_issue_uid: base.collection[0]!.uid,
      from_qualified_id: base.collection[0]!.qualified_id,
      from_status: 'open',
      to_issue_id: 2,
      to_issue_uid: '01J00000000000000000000004',
      to_qualified_id: 'other-project#b1',
      to_status: 'open',
      type: 'blocks',
      author: 'user-a',
      created_at: '2026-08-01T12:00:00Z',
    }
    const accepted = {
      ...base,
      selected: { ...availableSelection(base.collection[0]), links: [link] },
    }
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const path = new URL(requestOf(input, init).url).pathname
        if (path === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (path.endsWith('/recurrences')) return Response.json({ recurrences: [] })
        if (path.endsWith('/references')) return Response.json({ statuses: [] })
        return Response.json(accepted, { headers: { ETag: '"snapshot-1"' } })
      }),
    )
    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Complete…' }))
    expect(
      within(screen.getByRole('dialog', { name: 'Complete task' })).getByText(
        '1 open task loses this blocker.',
      ),
    ).toBeTruthy()
  })

  function recurrenceDeletionSetup() {
    history.replaceState(
      null,
      '',
      '/kata?scope=01J00000000000000000000002&issue=01J00000000000000000000001#direct=1',
    )
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const base = snapshot()
    return {
      ...base,
      selected: {
        state: 'available',
        issue: { ...base.collection[0], revision: 3 },
        comments: [],
        labels: [],
        links: [],
        recurrences: [
          {
            id: 5,
            uid: '01J00000000000000000000005',
            project_id: 7,
            rrule: 'FREQ=WEEKLY',
            dtstart: '2026-08-01',
            timezone: 'UTC',
            template_title: 'Weekly example',
            template_body: '',
            template_labels: [],
            template_metadata: {},
            author: 'user-a',
            revision: 4,
            created_at: '2026-08-01T09:00:00.000Z',
            updated_at: '2026-08-01T12:00:00.000Z',
          },
        ],
        history: [],
      },
    }
  }

  async function stopRepeatingFromHeader(): Promise<HTMLElement> {
    await fireEvent.click(await screen.findByRole('button', { name: /1 repeating task/ }))
    await fireEvent.click(screen.getByRole('button', { name: 'Stop repeating…' }))
    const dialog = screen.getByRole('dialog', { name: 'Stop repeating' })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Stop repeating' }))
    return dialog
  }

  it.each(['accepted', 'refused'])(
    'sends the visible recurrence revision when deleting: %s',
    async (result) => {
      const accepted = recurrenceDeletionSetup()
      const fetcher = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        if (request.method === 'DELETE') {
          return result === 'accepted'
            ? new Response(null, { status: 204 })
            : Response.json(
                { error: { code: 'revision_conflict', message: 'Recurrence changed' } },
                { status: 412 },
              )
        }
        if (request.url.endsWith('/api/v1/projects/7/recurrences'))
          return Response.json({ recurrences: accepted.selected.recurrences })
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: '"snapshot-1"' },
        })
      })
      vi.stubGlobal('fetch', fetcher)

      render(App)
      const dialog = await stopRepeatingFromHeader()
      await waitFor(() => {
        const deletions = fetcher.mock.calls
          .map(([input, init]) => requestOf(input, init))
          .filter((request) => request.method === 'DELETE')
        expect(deletions.map((request) => request.headers.get('If-Match'))).toEqual(['"rev-4"'])
      })
      if (result === 'accepted')
        await waitFor(() =>
          expect(screen.queryByRole('dialog', { name: 'Stop repeating' })).toBeNull(),
        )
      else expect(dialog.isConnected).toBe(true)
    },
  )

  it.each([
    ['create without a daemon default', 'create', '', false, '', ''],
    ['create with a daemon default', 'create', 'Europe/Paris', false, '', 'Europe/Paris'],
    ['create with Local', 'create', 'Local', false, '', ''],
    [
      'create with task timezone',
      'create',
      'Asia/Tokyo',
      false,
      'America/New_York',
      'America/New_York',
    ],
    ['edit with a daemon default', 'edit', 'Europe/Paris', false, '', 'Europe/Paris'],
    ['failed lookup', 'create', '', true, '', ''],
  ])(
    'resolves the daemon default on %s',
    async (_name, action, daemonZone, failed, taskZone, expected) => {
      const accepted = recurrenceDeletionSetup()
      accepted.selected.issue.metadata = { ...accepted.selected.issue.metadata, timezone: taskZone }
      let body: Record<string, unknown> | undefined
      const fetcher = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const path = new URL(request.url).pathname
        if (path.endsWith('/health'))
          return Response.json(daemonZone ? { default_timezone: daemonZone } : {}, {
            status: failed ? 500 : 200,
          })
        if (
          (request.method === 'POST' || request.method === 'PATCH') &&
          path.includes('/recurrences')
        ) {
          body = await jsonRecord(request)
          return Response.json({}, { status: request.method === 'POST' ? 201 : 200 })
        }
        if (path.endsWith('/recurrences'))
          return Response.json({ recurrences: accepted.selected.recurrences })
        return new Response(JSON.stringify(accepted), {
          status: 200,
          headers: { 'Content-Type': 'application/json', ETag: '"snapshot-1"' },
        })
      })
      vi.stubGlobal('fetch', fetcher)
      render(App)
      if (action === 'edit') {
        await fireEvent.click(await screen.findByRole('button', { name: /1 repeating task/ }))
        await fireEvent.click(screen.getByRole('button', { name: 'Edit' }))
        await fireEvent.click(screen.getByRole('combobox', { name: /^Timezone:/ }))
        await fireEvent.click(screen.getByRole('option', { name: 'System default' }))
      } else {
        await fireEvent.click(await screen.findByRole('button', { name: 'Repeats…' }))
      }
      await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
      if (failed) {
        await screen.findByText(/timezone/i, { selector: '[role="alert"]' })
        expect(body).toBeUndefined()
      } else {
        await waitFor(() => expect(body).toBeDefined())
        expect(body).toMatchObject({
          timezone: expected || Intl.DateTimeFormat().resolvedOptions().timeZone,
        })
      }
    },
  )

  it('omits a client actor from temporary claims in identity mode', async () => {
    history.replaceState(null, '', '/kata?issue=01J00000000000000000000001#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const base = snapshot()
    const accepted = {
      ...base,
      selected: {
        state: 'available',
        issue: base.collection[0],
        comments: [],
        labels: [],
        links: [],
        recurrences: [],
        history: [],
      },
    }
    const claims: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        if (request.method === 'POST' && request.url.endsWith('/actions/claim')) {
          claims.push(request)
          return Response.json({ issue: base.collection[0], events: [], changed: false })
        }
        return Response.json(accepted, { headers: { ETag: '"snapshot-1"' } })
      }),
    )

    render(App)
    await fireEvent.click(await screen.findByRole('combobox', { name: /Assignment duration/ }))
    await fireEvent.click(screen.getByRole('option', { name: '1 hour' }))

    await waitFor(() => expect(claims).toHaveLength(1))
    expect(await claims[0]!.json()).toEqual({ ttl_seconds: 3600 })
  })

  it('reuses the comment idempotency key after an uncertain response', async () => {
    history.replaceState(null, '', '/kata?issue=01J00000000000000000000001#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const base = snapshot()
    const accepted = {
      ...base,
      selected: {
        state: 'available',
        issue: base.collection[0],
        comments: [],
        labels: [],
        links: [],
        recurrences: [],
        history: [],
      },
    }
    const commentRequests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const target = new URL(request.url)
        if (target.pathname.endsWith('/comments') && request.method === 'POST') {
          commentRequests.push(request)
          if (commentRequests.length === 1) return new Response('', { status: 502 })
          return Response.json({
            issue: base.collection[0],
            comment: {
              id: 9,
              uid: '01J00000000000000000000009',
              issue_id: 1,
              author: 'user-a',
              body: 'Retry-safe comment',
              created_at: '2026-08-01T12:00:00.000Z',
            },
            event: null,
            changed: false,
          })
        }
        return Response.json(accepted, { headers: { ETag: '"snapshot-1"' } })
      }),
    )

    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Add comment' }))
    const editor = await screen.findByRole('textbox', { name: 'Comment' })
    await fireEvent.input(editor, { target: { value: 'Retry-safe comment' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))
    await waitFor(() => expect(commentRequests).toHaveLength(1))
    const addComment = screen.getByRole<HTMLButtonElement>('button', { name: 'Add comment' })
    await waitFor(() => expect(addComment.disabled).toBe(false))
    await fireEvent.click(addComment)
    await waitFor(() => expect(commentRequests).toHaveLength(2))

    const keys = commentRequests.map((request) => request.headers.get('Idempotency-Key'))
    expect(keys[0]).toBeTruthy()
    expect(keys[1]).toBe(keys[0])
  })

  it('retries a typed reply with the same key and changes the key for force', async () => {
    history.replaceState(null, '', '/kata?issue=01J00000000000000000000001#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const base = snapshot()
    const targetUID = '01J00000000000000000000009'
    const accepted = {
      ...base,
      selected: {
        state: 'available',
        issue: base.collection[0],
        comments: [
          {
            id: 9,
            uid: targetUID,
            handle: 'c:000009',
            issue_uid: base.collection[0]!.uid,
            author: 'finder',
            body: 'Finding',
            created_at: '2026-08-01T12:00:00Z',
          },
        ],
        labels: [],
        links: [],
        recurrences: [],
        history: [],
      },
    }
    const requests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        if (request.method === 'POST' && new URL(request.url).pathname.endsWith('/comments')) {
          requests.push(request)
          if (requests.length === 1) return new Response('', { status: 502 })
          if (requests.length === 2)
            return Response.json(
              {
                error: {
                  code: 'duplicate_reply',
                  message: 'a reply of this kind already exists (c:000010)',
                },
              },
              { status: 409 },
            )
          return Response.json({
            issue: base.collection[0],
            comment: {
              uid: '01J00000000000000000000010',
              author: 'worker',
              body: 'Answer',
              created_at: '2026-08-01T12:00:01Z',
            },
            changed: false,
            event: null,
          })
        }
        return Response.json(accepted, { headers: { ETag: '"snapshot-typed"' } })
      }),
    )
    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Reply' }))
    await fireEvent.input(await screen.findByRole('textbox', { name: 'Reply evidence' }), {
      target: { value: 'Answer' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))
    await waitFor(() => expect(requests).toHaveLength(1))
    const send = screen.getByRole<HTMLButtonElement>('button', { name: 'Add comment' })
    await waitFor(() => expect(send.disabled).toBe(false))
    await fireEvent.click(send)
    await waitFor(() => expect(requests).toHaveLength(2))
    await fireEvent.click(await screen.findByRole('button', { name: 'Send another reply' }))
    await waitFor(() => expect(requests).toHaveLength(3))
    const keys = requests.map((r) => r.headers.get('Idempotency-Key'))
    expect(keys[0]).toBeTruthy()
    expect(keys[1]).toBe(keys[0])
    expect(keys[2]).not.toBe(keys[0])
    expect(await requests[0]!.json()).toMatchObject({
      body: 'Answer',
      reply_to: targetUID,
      kind: 'reply',
      force: false,
    })
    expect(await requests[2]!.json()).toMatchObject({
      reply_to: targetUID,
      kind: 'reply',
      force: true,
    })
  })

  it('preserves a comment draft and its error during transparent session renewal', async () => {
    const renewal = Promise.withResolvers<void>()
    history.replaceState(null, '', '/kata?issue=01J00000000000000000000001')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'expired-session', csrf: 'expired-csrf' }),
    )
    const base = snapshot()
    const accepted = {
      ...base,
      selected: {
        state: 'available',
        issue: base.collection[0],
        comments: [],
        labels: [],
        links: [],
        recurrences: [],
        history: [],
      },
    }
    let commentRejected = false
    let renewedSnapshotAccepted = false
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const target = new URL(request.url)
        if (target.pathname.endsWith('/comments') && request.method === 'POST') {
          commentRejected = true
          return new Response('', {
            status: 401,
            headers: { 'X-Kata-Web-Authentication': 'loopback' },
          })
        }
        if (target.pathname === '/api/v1/ui/session/local') {
          await renewal.promise
          return Response.json({
            session: 'renewed-session',
            csrf: 'renewed-csrf',
            return_path: '/kata?issue=01J00000000000000000000001',
            writable: true,
            updates: 'poll',
            actor_policy: 'identity',
          })
        }
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (target.pathname.endsWith('/api/v1/ui/references')) {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (request.headers.get('X-Kata-Web-Session') === 'renewed-session') {
          renewedSnapshotAccepted = true
        }
        return Response.json(accepted, { headers: { ETag: '"snapshot-1"' } })
      }),
    )

    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Add comment' }))
    const editor = await screen.findByRole('textbox', { name: 'Comment' })
    await fireEvent.input(editor, { target: { value: 'Keep this draft' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Add comment' }))

    await waitFor(() => expect(commentRejected).toBe(true))
    await screen.findByText("Can't make changes. Refresh or check access.")
    renewal.resolve()
    await waitFor(() =>
      expect(screen.getByRole<HTMLTextAreaElement>('textbox', { name: 'Comment' }).value).toBe(
        'Keep this draft',
      ),
    )
    await waitFor(() =>
      expect(sessionStorage.getItem('kata.web.session.v1')).toContain('renewed-session'),
    )
    await waitFor(() => expect(renewedSnapshotAccepted).toBe(true))
    expect(screen.getByText("Can't make changes. Refresh or check access.")).toBeTruthy()
    await waitFor(() =>
      expect(
        screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled'),
      ).toBeNull(),
    )
    await waitFor(() =>
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Add comment' }).disabled).toBe(
        true,
      ),
    )
  })

  it('drops a board Ask draft when its send loses the session and the tab renews', async () => {
    history.replaceState(null, '', '/kata?scope=01J00000000000000000000002&layout=board')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'expired-session', csrf: 'expired-csrf' }),
    )
    const accepted = snapshot()
    Object.assign(accepted.collection[0]!, { owner: 'agent-a' })
    let askRejected = false
    let renewedSnapshotAccepted = false
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const target = new URL(request.url)
        if (target.pathname.endsWith('/notifications') && request.method === 'POST') {
          askRejected = true
          return new Response('', {
            status: 401,
            headers: { 'X-Kata-Web-Authentication': 'loopback' },
          })
        }
        if (target.pathname === '/api/v1/ui/session/local') {
          return Response.json({
            session: 'renewed-session',
            csrf: 'renewed-csrf',
            return_path: '/kata?scope=01J00000000000000000000002&layout=board',
            writable: true,
            updates: 'poll',
            actor_policy: 'identity',
          })
        }
        if (target.pathname === '/api/v1/ui/daemons') return Response.json(daemonRoster())
        if (target.pathname.endsWith('/api/v1/ui/references')) {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (request.headers.get('X-Kata-Web-Session') === 'renewed-session') {
          renewedSnapshotAccepted = true
        }
        return Response.json(accepted, { headers: { ETag: '"snapshot-1"' } })
      }),
    )

    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Actions for Example issue' }))
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Ask agent-a…' }))
    await fireEvent.input(screen.getByRole('textbox', { name: 'Message' }), {
      target: { value: 'Typed under the old session' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Send request' }))

    await waitFor(() => expect(askRejected).toBe(true))
    await waitFor(() => expect(renewedSnapshotAccepted).toBe(true))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Ask agent-a' })).toBeNull())
  })

  it('keeps empty Inbox capture and Today task creation enabled during a disconnect reload', async () => {
    const live = snapshot()
    live.catalog = []
    live.collection = []
    history.replaceState(null, '', '/kata?view=all-open#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    live.capabilities.updates = 'sse'
    let stream: ReadableStreamDefaultController<Uint8Array> | undefined
    let fullReads = 0
    const reload = Promise.withResolvers<Response>()
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const path = new URL(request.url).pathname
        if (path === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (path.endsWith('/references')) return Response.json({ statuses: [] })
        if (path.endsWith('/recurrences')) return Response.json({ recurrences: [] })
        if (path === '/api/v1/events/stream') {
          return new Response(
            new ReadableStream<Uint8Array>({
              start(controller) {
                stream = controller
              },
            }),
            { headers: { 'Content-Type': 'text/event-stream' } },
          )
        }
        if (path === '/api/v1/ui/snapshot') {
          if (new URL(request.url).searchParams.get('limit') === '200') return emptyPage()
          if (request.headers.has('If-None-Match')) return new Response(null, { status: 304 })
          if (++fullReads >= 2) return reload.promise
        }
        return Response.json(live, { headers: { ETag: '"snapshot-1"' } })
      }),
    )
    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: /^Inbox/ }))
    const input = await screen.findByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
    await waitFor(() => expect(stream).toBeDefined())
    stream!.close()
    await waitFor(() => expect(fullReads).toBe(2))
    expect(screen.getByRole('textbox', { name: 'Quick capture' })).toBe(input)
    expect(input.disabled).toBe(false)
    expect(screen.getByRole('button', { name: 'Add' }).getAttribute('aria-disabled')).toBeNull()

    history.pushState(null, '', '/kata?view=today')
    window.dispatchEvent(new PopStateEvent('popstate'))
    await waitFor(() => expect(fullReads).toBe(3))
    expect(
      screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled'),
    ).toBeNull()
    reload.resolve(Response.json(live))
  })

  it('refreshes without blocking edits when live updates disconnect', async () => {
    history.replaceState(null, '', '/kata?view=all-open#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const initial = snapshot()
    initial.capabilities.updates = 'sse'
    Object.assign(initial.capabilities, { token_audit_read: true, access_admin: true })
    const refreshed = snapshot()
    Object.assign(refreshed.capabilities, { token_audit_read: true, access_admin: true })
    refreshed.cursor = initial.cursor
    refreshed.catalog.push({
      project: {
        active: true,
        id: 8,
        uid: '01J00000000000000000000003',
        name: 'shared-project',
        metadata: {},
        revision: 1,
        created_at: '2026-08-01T09:00:00.000Z',
      },
      stats: { Open: 1, Closed: 0, LastEventAt: '2026-08-01T11:00:00.000Z' },
    })
    refreshed.collection.push({
      ...refreshed.collection[0]!,
      id: 2,
      uid: '01J00000000000000000000004',
      project_id: 8,
      project_uid: '01J00000000000000000000003',
      project_name: 'shared-project',
      short_id: 'b2',
      qualified_id: 'shared-project#b2',
      title: 'Previously existing shared issue',
    })
    const snapshotRequests: Request[] = []
    let completeRefresh: ((response: Response) => void) | undefined
    const refreshResponse = new Promise<Response>((resolve) => {
      completeRefresh = resolve
    })
    let streamRequests = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/events/stream') {
          streamRequests += 1
          return new Response(
            new ReadableStream({
              start(controller) {
                if (streamRequests === 1) controller.close()
              },
            }),
            { status: 200, headers: { 'Content-Type': 'text/event-stream' } },
          )
        }
        if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (target.pathname === '/api/v1/ui/references') {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname === '/api/v1/ui/snapshot') {
          if (target.searchParams.get('limit') === '200') return emptyPage()
          snapshotRequests.push(request)
          if (snapshotRequests.length === 1) {
            return Response.json(initial, { headers: { ETag: '"snapshot-1"' } })
          }
          if (snapshotRequests.length === 2) return refreshResponse
          return Response.json(refreshed, { headers: { ETag: '"snapshot-2"' } })
        }
        throw new Error(`Unexpected request ${target.pathname}`)
      }),
    )

    render(App)

    expect(await screen.findByRole('button', { name: /Example issue/ })).not.toBeNull()
    await waitFor(() => expect(snapshotRequests).toHaveLength(2))
    expect(snapshotRequests[1]?.headers.has('If-None-Match')).toBe(false)
    expect(
      screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled'),
    ).toBeNull()
    expect(screen.queryByRole('button', { name: /Previously existing shared issue/ })).toBeNull()

    completeRefresh?.(Response.json(refreshed, { headers: { ETag: '"snapshot-2"' } }))
    expect(
      await screen.findByRole('button', { name: /Previously existing shared issue/ }),
    ).not.toBeNull()
    await waitFor(() =>
      expect(
        screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled'),
      ).toBeNull(),
    )
    await waitFor(() => expect(streamRequests).toBeGreaterThanOrEqual(2), { timeout: 5000 })
    await waitFor(() =>
      expect(screen.queryByRole('status', { name: 'Active connection' })).toBeNull(),
    )
    await fireEvent.click(screen.getByRole('button', { name: 'Settings' }))
    expect(await settingsCategory('Access')).not.toBeNull()
    await fireEvent.click(await settingsCategory('Access'))
    expect(await screen.findByRole('heading', { name: 'Teams' })).not.toBeNull()
  }, 15_000)

  it('restores owner settings after a quiet SSE reconnect', async () => {
    history.replaceState(null, '', '/kata?view=credentials#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'admin-session', csrf: 'admin-csrf' }),
    )
    const current = snapshot()
    current.capabilities.updates = 'sse'
    Object.assign(current.capabilities, { token_audit_read: true, access_admin: true })
    let streamRequests = 0
    const snapshotRequests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/events/stream') {
          streamRequests += 1
          return new Response(
            new ReadableStream({
              start(controller) {
                if (streamRequests === 1) controller.close()
              },
            }),
            { status: 200, headers: { 'Content-Type': 'text/event-stream' } },
          )
        }
        if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (target.pathname === '/api/v1/ui/references') {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname === '/api/v1/ui/snapshot') {
          snapshotRequests.push(request)
          return Response.json(current, {
            headers: { ETag: `"snapshot-${snapshotRequests.length}"` },
          })
        }
        if (target.pathname === '/api/v1/tokens') {
          return Response.json({ observed_at: '2026-08-01T12:00:00Z', tokens: [] })
        }
        throw new Error(`Unexpected request ${request.method} ${target.pathname}`)
      }),
    )

    render(App)

    expect(await screen.findByRole('heading', { name: 'Tokens' })).not.toBeNull()
    await waitFor(() => expect(snapshotRequests.length).toBeGreaterThanOrEqual(2))
    await waitFor(() => expect(streamRequests).toBeGreaterThanOrEqual(2))
    expect(await settingsCategory('Access')).not.toBeNull()
  })

  it('refreshes authority when the initial SSE connection opens', async () => {
    history.replaceState(null, '', '/kata?view=all-open#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const initial = snapshot()
    initial.capabilities.updates = 'sse'
    initial.catalog.push({
      project: {
        active: true,
        id: 8,
        uid: '01J00000000000000000000003',
        name: 'shared-project',
        metadata: {},
        revision: 1,
        created_at: '2026-08-01T09:00:00.000Z',
      },
      stats: { Open: 1, Closed: 0, LastEventAt: '2026-08-01T11:00:00.000Z' },
    })
    initial.collection.push({
      ...initial.collection[0]!,
      id: 2,
      uid: '01J00000000000000000000004',
      project_id: 8,
      project_uid: '01J00000000000000000000003',
      project_name: 'shared-project',
      short_id: 'b2',
      qualified_id: 'shared-project#b2',
      title: 'Revoked project issue',
    })
    const refreshed = snapshot()
    refreshed.capabilities.updates = 'sse'
    refreshed.cursor = initial.cursor

    const snapshotRequests: Request[] = []
    let completeInitialStream: ((response: Response) => void) | undefined
    const initialStream = new Promise<Response>((resolve) => {
      completeInitialStream = resolve
    })
    let initialStreamSignal: AbortSignal | undefined
    let streamRequests = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/events/stream') {
          streamRequests += 1
          if (streamRequests === 1) {
            initialStreamSignal = init?.signal ?? undefined
            return initialStream
          }
          return new Response(
            new ReadableStream({
              start(controller) {
                init?.signal?.addEventListener('abort', () => controller.close(), { once: true })
              },
            }),
            { status: 200, headers: { 'Content-Type': 'text/event-stream' } },
          )
        }
        if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (target.pathname === '/api/v1/ui/references') {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname === '/api/v1/ui/snapshot') {
          if (target.searchParams.get('limit') === '200') return emptyPage()
          snapshotRequests.push(request)
          const etag = snapshotRequests.length === 1 ? '"snapshot-1"' : '"snapshot-2"'
          if (request.headers.get('If-None-Match') === etag) {
            return new Response(null, { status: 304 })
          }
          return Response.json(snapshotRequests.length === 1 ? initial : refreshed, {
            headers: { ETag: etag },
          })
        }
        throw new Error(`Unexpected request ${request.method} ${target.pathname}`)
      }),
    )

    render(App)

    expect(await screen.findByRole('button', { name: /Revoked project issue/ })).not.toBeNull()
    await waitFor(() => expect(snapshotRequests).toHaveLength(1))
    await waitFor(() => expect(streamRequests).toBe(1))

    completeInitialStream?.(
      new Response(
        new ReadableStream({
          start(controller) {
            // The response stays open until App unmount aborts its request.
            initialStreamSignal?.addEventListener('abort', () => controller.close(), { once: true })
            controller.enqueue(new TextEncoder().encode(': connected\n\n'))
          },
        }),
        { status: 200, headers: { 'Content-Type': 'text/event-stream' } },
      ),
    )

    await waitFor(() => expect(snapshotRequests).toHaveLength(2))
    expect(snapshotRequests[1]?.headers.get('If-None-Match')).toBe('"snapshot-1"')
    await waitFor(() =>
      expect(screen.queryByRole('button', { name: /Revoked project issue/ })).toBeNull(),
    )
  })

  it('revalidates without normalizing again when SSE opens after load and row selection', async () => {
    history.replaceState(null, '', '/kata?view=inbox#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const current = snapshot()
    current.capabilities.updates = 'sse'
    current.catalog[0]!.project.metadata = { role: 'inbox' }
    const snapshotRequests: Request[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/events/stream') {
          return new Response(
            new ReadableStream({
              start(controller) {
                init?.signal?.addEventListener('abort', () => controller.close(), { once: true })
              },
            }),
            { status: 200, headers: { 'Content-Type': 'text/event-stream' } },
          )
        }
        if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (target.pathname === '/api/v1/ui/references') {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname === '/api/v1/ui/snapshot') {
          if (target.searchParams.get('limit') === '200') return emptyPage()
          snapshotRequests.push(request)
          if (target.searchParams.has('selected_issue_uid')) {
            if (request.headers.get('If-None-Match') === '"snapshot-selected"') {
              return new Response(null, { status: 304 })
            }
            return Response.json(
              {
                ...current,
                selected: availableSelection(current.collection[0]),
              },
              { headers: { ETag: '"snapshot-selected"' } },
            )
          }
          if (request.headers.get('If-None-Match') === '"snapshot-1"') {
            return new Response(null, { status: 304 })
          }
          return Response.json(current, { headers: { ETag: '"snapshot-1"' } })
        }
        throw new Error(`Unexpected request ${request.method} ${target.pathname}`)
      }),
    )

    const normalizations = vi.mocked(normalizeKataUISnapshot).mock.calls.length
    render(App)

    await waitFor(() => expect(snapshotRequests).toHaveLength(2))
    await waitFor(() =>
      expect(
        screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled'),
      ).toBeNull(),
    )
    await tick()
    expect(normalizeKataUISnapshot).toHaveBeenCalledTimes(normalizations + 1)
    await fireEvent.click(screen.getByRole('button', { name: /Example issue/ }))

    await waitFor(() => expect(snapshotRequests).toHaveLength(4))
    expect(new URL(snapshotRequests[2]!.url).searchParams.get('selected_issue_uid')).toBe(
      '01J00000000000000000000001',
    )
    expect(snapshotRequests[2]?.headers.has('If-None-Match')).toBe(false)
    expect(snapshotRequests[3]?.headers.get('If-None-Match')).toBe('"snapshot-selected"')
    await waitFor(() =>
      expect(
        screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled'),
      ).toBeNull(),
    )
    await tick()
    expect(normalizeKataUISnapshot).toHaveBeenCalledTimes(normalizations + 2)
  })

  it('refreshes membership after an SSE reconnect opens', async () => {
    history.replaceState(null, '', '/kata?view=all-open#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const initial = snapshot()
    initial.capabilities.updates = 'sse'
    const refreshed = snapshot()
    refreshed.capabilities.updates = 'sse'
    refreshed.cursor = initial.cursor
    refreshed.catalog.push({
      project: {
        active: true,
        id: 8,
        uid: '01J00000000000000000000003',
        name: 'shared-project',
        metadata: {},
        revision: 1,
        created_at: '2026-08-01T09:00:00.000Z',
      },
      stats: { Open: 1, Closed: 0, LastEventAt: '2026-08-01T11:00:00.000Z' },
    })
    refreshed.collection.push({
      ...refreshed.collection[0]!,
      id: 2,
      uid: '01J00000000000000000000004',
      project_id: 8,
      project_uid: '01J00000000000000000000003',
      project_name: 'shared-project',
      short_id: 'b2',
      qualified_id: 'shared-project#b2',
      title: 'Previously existing shared issue',
    })

    const snapshotRequests: Request[] = []
    let completeDisconnectRefresh: ((response: Response) => void) | undefined
    const disconnectRefresh = new Promise<Response>((resolve) => {
      completeDisconnectRefresh = resolve
    })
    let completeReconnectRefresh: ((response: Response) => void) | undefined
    const reconnectRefresh = new Promise<Response>((resolve) => {
      completeReconnectRefresh = resolve
    })
    let completeReconnectedStream: ((response: Response) => void) | undefined
    const reconnectedStream = new Promise<Response>((resolve) => {
      completeReconnectedStream = resolve
    })
    let streamRequests = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request = requestOf(input, init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/events/stream') {
          streamRequests += 1
          if (streamRequests === 1) {
            return new Response(
              new ReadableStream({
                start(controller) {
                  controller.close()
                },
              }),
              { status: 200, headers: { 'Content-Type': 'text/event-stream' } },
            )
          }
          if (streamRequests === 2) return reconnectedStream
          return new Response(new ReadableStream(), {
            status: 200,
            headers: { 'Content-Type': 'text/event-stream' },
          })
        }
        if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (target.pathname === '/api/v1/ui/references') {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname === '/api/v1/ui/snapshot') {
          if (target.searchParams.get('limit') === '200') return emptyPage()
          snapshotRequests.push(request)
          if (snapshotRequests.length === 1) {
            return Response.json(initial, { headers: { ETag: '"snapshot-1"' } })
          }
          if (snapshotRequests.length === 2) return disconnectRefresh
          if (snapshotRequests.length === 3) return reconnectRefresh
          return Response.json(refreshed, {
            headers: { ETag: `"snapshot-${snapshotRequests.length}"` },
          })
        }
        throw new Error(`Unexpected request ${request.method} ${target.pathname}`)
      }),
    )

    render(App)

    expect(await screen.findByRole('button', { name: /Example issue/ })).not.toBeNull()
    await waitFor(() => expect(snapshotRequests).toHaveLength(2))
    completeDisconnectRefresh?.(Response.json(initial, { headers: { ETag: '"snapshot-2"' } }))
    await waitFor(() => expect(streamRequests).toBeGreaterThanOrEqual(2), { timeout: 5000 })

    completeReconnectedStream?.(
      new Response(new ReadableStream(), {
        status: 200,
        headers: { 'Content-Type': 'text/event-stream' },
      }),
    )
    await waitFor(() => expect(snapshotRequests).toHaveLength(3))
    expect(snapshotRequests[2]?.headers.has('If-None-Match')).toBe(false)
    expect(screen.queryByRole('button', { name: /Previously existing shared issue/ })).toBeNull()

    completeReconnectRefresh?.(Response.json(refreshed, { headers: { ETag: '"snapshot-3"' } }))
    expect(
      await screen.findByRole('button', { name: /Previously existing shared issue/ }),
    ).not.toBeNull()
    await waitFor(() =>
      expect(
        screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled'),
      ).toBeNull(),
    )
  }, 15_000)

  it('keeps a reset refresh unconditional across 401 and transparent reauthentication', async () => {
    history.replaceState(null, '', '/kata#direct=1')
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const initial = snapshot()
    initial.capabilities.updates = 'sse'
    const refreshed = snapshot()
    const snapshotRequests: Request[] = []
    let streamRequests = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const request =
          input instanceof Request
            ? input
            : new Request(new URL(String(input), window.location.origin), init)
        const target = new URL(request.url)
        if (target.pathname === '/api/v1/events/stream') {
          streamRequests += 1
          return new Response(
            new ReadableStream({
              start(controller) {
                if (streamRequests === 1) {
                  controller.enqueue(
                    new TextEncoder().encode(
                      'id: 13\nevent: sync.reset_required\ndata: {"reset_required":true}\n\n',
                    ),
                  )
                }
                controller.close()
              },
            }),
            { status: 200, headers: { 'Content-Type': 'text/event-stream' } },
          )
        }
        if (target.pathname === '/api/v1/ui/session/local') {
          return Response.json({
            session: 'renewed-session',
            csrf: 'renewed-csrf',
            return_path: '/kata',
            writable: true,
            updates: 'sse',
            actor_policy: 'request',
          })
        }
        if (target.pathname === '/api/v1/ui/references') {
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        }
        if (target.pathname === '/api/v1/ui/snapshot') {
          if (target.searchParams.get('limit') === '200') return emptyPage()
          snapshotRequests.push(request)
          if (snapshotRequests.length === 1) {
            return Response.json(initial, { headers: { ETag: '"snapshot-1"' } })
          }
          if (snapshotRequests.length === 2) {
            return new Response('', {
              status: 401,
              headers: { 'X-Kata-Web-Authentication': 'loopback' },
            })
          }
          if (request.headers.has('If-None-Match')) {
            return new Response(null, { status: 304 })
          }
          return Response.json(refreshed, { headers: { ETag: '"snapshot-2"' } })
        }
        throw new Error(`Unexpected request: ${request.method} ${target.pathname}`)
      }),
    )

    render(App)

    await waitFor(() => expect(snapshotRequests).toHaveLength(3))
    expect(snapshotRequests[2]?.headers.has('If-None-Match')).toBe(false)
    await waitFor(() =>
      expect(
        screen.queryByText('Workspace data may be out of date. Editing is paused.'),
      ).toBeNull(),
    )
  })

  describe('app_opened telemetry', () => {
    const telemetryPath = '/api/v1/ui/telemetry'
    const storeSession = (session = 'tab-session', csrf = 'tab-csrf') =>
      sessionStorage.setItem('kata.web.session.v1', JSON.stringify({ session, csrf }))
    const references = () => Response.json({ issues: [], labels: [], owners: [], projects: [] })

    function expectServingDaemonPost(
      request: Request | undefined,
      session = 'tab-session',
      csrf = 'tab-csrf',
    ) {
      expect(request).toBeDefined()
      expect(request!.method).toBe('POST')
      expect(new URL(request!.url).pathname).toBe(telemetryPath)
      expect(request!.headers.get('X-Kata-Web-Daemon')).toBeNull()
      expect(request!.headers.get('X-Kata-Web-Session')).toBe(session)
      expect(request!.headers.get('X-Kata-CSRF')).toBe(csrf)
    }

    it('reports accepted screens through the serving daemon', async () => {
      storeSession()
      const telemetry: Request[] = []
      let rejectedSnapshots = 0
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          const target = new URL(request.url)
          const path = target.pathname
          if (
            path.endsWith('/api/v1/ui/snapshot') &&
            target.searchParams.get('view') === 'logbook'
          ) {
            rejectedSnapshots += 1
            return new Response('', { status: 503 })
          }
          if (path === telemetryPath) {
            if ((await jsonRecord(request.clone())).event === 'screen_viewed')
              telemetry.push(request)
            return telemetryAccepted()
          }
          if (path === '/api/v1/ui/daemons') return Response.json(daemonRoster())
          if (path.endsWith('/api/v1/ui/references')) return references()
          return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
        }),
      )
      render(App)
      await waitFor(() => expect(telemetry).toHaveLength(1))
      expectServingDaemonPost(telemetry[0])
      await expect(telemetry[0]!.clone().json()).resolves.toEqual({
        event: 'screen_viewed',
        properties: { screen: 'inbox', surface: 'web' },
      })
      history.pushState(null, '', '/kata?view=today')
      window.dispatchEvent(new PopStateEvent('popstate'))
      await waitFor(() => expect(telemetry).toHaveLength(2))
      history.pushState(null, '', '/kata?view=logbook')
      window.dispatchEvent(new PopStateEvent('popstate'))
      await waitFor(() => expect(rejectedSnapshots).toBeGreaterThan(0))
      await tick()
      expect(telemetry).toHaveLength(2)
    })

    it('removes session-ended handlers after a disabled receipt', async () => {
      const addVisitListener = vi.spyOn(window, 'addEventListener')
      const removeVisitListener = vi.spyOn(window, 'removeEventListener')
      storeSession()
      const telemetry: Request[] = []
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          const path = new URL(request.url).pathname
          if (path === telemetryPath) {
            telemetry.push(request)
            const { properties } = await jsonRecord(request.clone())
            if (isRecord(properties) && properties.screen === 'today') {
              return Response.json({ status: 'disabled' }, { status: 202 })
            }
            return telemetryAccepted()
          }
          if (path === '/api/v1/ui/daemons') return Response.json(daemonRoster())
          if (path.endsWith('/api/v1/ui/references')) return references()
          return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
        }),
      )
      render(App)
      await screen.findByRole('region', { name: 'Kata workspace' })
      await waitFor(() => expect(telemetry).toHaveLength(1))
      await waitFor(() =>
        expect(addVisitListener).toHaveBeenCalledWith('pagehide', expect.any(Function)),
      )
      removeVisitListener.mockClear()
      history.pushState(null, '', '/kata?view=today')
      window.dispatchEvent(new PopStateEvent('popstate'))
      await waitFor(() =>
        expect(removeVisitListener).toHaveBeenCalledWith('pagehide', expect.any(Function)),
      )
      const reports = telemetry.length
      history.pushState(null, '', '/kata?view=issues')
      window.dispatchEvent(new PopStateEvent('popstate'))
      window.dispatchEvent(new Event('pagehide'))
      window.dispatchEvent(new Event('focus'))
      await tick()
      expect(telemetry).toHaveLength(reports)
    })

    it('reports app_opened once on load', async () => {
      promoNotice.mockClear()
      let now = 0
      vi.spyOn(performance, 'now').mockImplementation(() => now)
      vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
      storeSession()
      const telemetry: Request[] = []
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          const path = new URL(request.url).pathname
          if (path === telemetryPath) {
            const event = (await jsonRecord(request.clone())).event
            if (event === 'app_opened' || event === 'session_ended') telemetry.push(request)
            return telemetryAccepted()
          }
          if (path === '/api/v1/ui/daemons') return Response.json(daemonRoster())
          if (path.endsWith('/api/v1/ui/references')) return references()
          return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
        }),
      )

      render(App)

      expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
      expect(promoNotice).toHaveBeenCalledOnce()
      expect(telemetry).toHaveLength(1)
      expectServingDaemonPost(telemetry[0])
      await expect(telemetry[0]!.json()).resolves.toEqual({
        event: 'app_opened',
        properties: { surface: 'web' },
      })
      now = 120_000
      window.dispatchEvent(new Event('pagehide'))
      await waitFor(() => expect(telemetry).toHaveLength(2))
      expectServingDaemonPost(telemetry[1])
      expect(telemetry[1]!.keepalive).toBe(true)
      await expect(telemetry[1]!.json()).resolves.toEqual({
        event: 'session_ended',
        properties: { surface: 'web', duration_bucket: '1_to_5m' },
      })
    })

    it('an anonymous viewer sends no app_opened', async () => {
      promoNotice.mockClear()
      const telemetry: Request[] = []
      const anonymous = snapshot()
      anonymous.capabilities.writable = false
      anonymous.capabilities.actor_policy = 'readonly'
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          const path = new URL(request.url).pathname
          if (path === telemetryPath) {
            telemetry.push(request)
            return telemetryAccepted()
          }
          if (path === '/api/v1/ui/session/local') return new Response('', { status: 404 })
          if (path === '/api/v1/ui/daemons') return Response.json(daemonRoster())
          if (path.endsWith('/api/v1/ui/references')) return references()
          return Response.json(anonymous, { headers: { ETag: '"snapshot-1"' } })
        }),
      )

      render(App)

      expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
      window.dispatchEvent(new Event('focus'))
      await tick()
      expect(sessionStorage.getItem('kata.web.session.v1')).toBeNull()
      window.dispatchEvent(new Event('pagehide'))
      expect(telemetry).toHaveLength(0)
      // Its claim would be rejected and open the sign-in page.
      expect(promoNotice).not.toHaveBeenCalled()
    })

    it('reports app_opened with the renewed session when the stored one is stale', async () => {
      let now = 0
      vi.spyOn(performance, 'now').mockImplementation(() => now)
      vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
      storeSession('stale-session', 'stale-csrf')
      const telemetry: Request[] = []
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          const path = new URL(request.url).pathname
          if (path === telemetryPath) {
            const event = (await jsonRecord(request.clone())).event
            if (event === 'app_opened' || event === 'session_ended') telemetry.push(request)
          }
          if (path === '/api/v1/ui/session/local') {
            return Response.json({
              session: 'local-session',
              csrf: 'local-csrf',
              return_path: '/kata',
              writable: true,
              updates: 'poll',
              actor_policy: 'request',
            })
          }
          if (request.headers.get('X-Kata-Web-Session') === 'stale-session') {
            return Response.json(
              { status: 401, error: { code: 'unauthorized', message: 'session expired' } },
              { status: 401, headers: { 'X-Kata-Web-Authentication': 'loopback' } },
            )
          }
          if (path === telemetryPath) return telemetryAccepted()
          if (path === '/api/v1/ui/daemons') return Response.json(daemonRoster())
          if (path.endsWith('/api/v1/ui/references')) return references()
          return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
        }),
      )

      render(App)

      expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
      await waitFor(() => expect(telemetry).toHaveLength(2))
      expectServingDaemonPost(telemetry[1], 'local-session', 'local-csrf')
      now = 120_000
      window.dispatchEvent(new Event('pagehide'))
      await waitFor(() => expect(telemetry).toHaveLength(3))
      expectServingDaemonPost(telemetry[2], 'local-session', 'local-csrf')
    })

    it('reports an ended visit after telemetry authentication recovers', async () => {
      let now = 0
      vi.spyOn(performance, 'now').mockImplementation(() => now)
      vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
      const addVisitListener = vi.spyOn(window, 'addEventListener')
      storeSession()
      let renew!: (response: Response) => void
      const authentication = new Promise<Response>((resolve) => {
        renew = resolve
      })
      let renewalRequested = false
      const visits: Request[] = []
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          const path = new URL(request.url).pathname
          if (path === '/api/v1/ui/session/local') {
            renewalRequested = true
            return authentication
          }
          if (path === telemetryPath) {
            const event = await jsonRecord(request.clone())
            if (event.event === 'session_ended') visits.push(request)
            if (
              isRecord(event.properties) &&
              event.properties.screen === 'scheduled' &&
              request.headers.get('X-Kata-Web-Session') === 'tab-session'
            ) {
              return Response.json(
                { error: { code: 'unauthorized', message: 'session expired' } },
                { status: 401, headers: { 'X-Kata-Web-Authentication': 'loopback' } },
              )
            }
            return telemetryAccepted()
          }
          if (path === '/api/v1/ui/daemons') return Response.json(daemonRoster())
          if (path.endsWith('/api/v1/ui/references')) return references()
          return Response.json(snapshot(), { headers: { ETag: '"snapshot-1"' } })
        }),
      )
      render(App)
      await screen.findByRole('region', { name: 'Kata workspace' })
      await waitFor(() =>
        expect(addVisitListener).toHaveBeenCalledWith('pagehide', expect.any(Function)),
      )
      now = 120_000
      await fireEvent.click(screen.getByRole('button', { name: 'Scheduled' }))
      await waitFor(() => expect(renewalRequested).toBe(true))
      window.dispatchEvent(new Event('pagehide'))
      expect(visits).toHaveLength(0)
      renew(
        Response.json({
          session: 'renewed-session',
          csrf: 'renewed-csrf',
          return_path: '/kata?view=scheduled',
          writable: true,
          updates: 'poll',
          actor_policy: 'request',
        }),
      )
      await waitFor(() => expect(visits).toHaveLength(1))
      expectServingDaemonPost(visits[0], 'renewed-session', 'renewed-csrf')
      await expect(visits[0]!.json()).resolves.toEqual({
        event: 'session_ended',
        properties: { surface: 'web', duration_bucket: '1_to_5m' },
      })
    })

    it('a background refresh after UTC midnight is not an opening', async () => {
      vi.useFakeTimers({ toFake: ['Date'] })
      vi.setSystemTime(new Date('2026-10-02T12:00:00Z'))
      history.replaceState(null, '', '/kata#direct=1')
      storeSession()
      const live = snapshot()
      live.capabilities.updates = 'sse'
      const telemetry: Request[] = []
      let snapshotReads = 0
      let stream: ReadableStreamDefaultController<Uint8Array> | undefined
      vi.stubGlobal(
        'fetch',
        vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
          const request = requestOf(input, init)
          const path = new URL(request.url).pathname
          if (path === telemetryPath) {
            if ((await jsonRecord(request.clone())).event === 'app_opened') telemetry.push(request)
            return telemetryAccepted()
          }
          if (path === '/api/v1/events/stream') {
            return new Response(
              new ReadableStream<Uint8Array>({
                start(controller) {
                  stream = controller
                },
              }),
              { status: 200, headers: { 'Content-Type': 'text/event-stream' } },
            )
          }
          if (path === '/api/v1/ui/references') return references()
          if (new URL(request.url).searchParams.get('limit') === '200') return emptyPage()
          snapshotReads += 1
          live.cursor = 11 + snapshotReads
          return Response.json(live, { headers: { ETag: `"snapshot-${snapshotReads}"` } })
        }),
      )

      render(App)

      expect(await screen.findByRole('region', { name: 'Kata workspace' })).not.toBeNull()
      await waitFor(() => expect(stream).toBeDefined())
      expect(telemetry).toHaveLength(1)
      const readsBeforeMidnight = snapshotReads

      vi.setSystemTime(new Date('2026-10-03T00:00:30Z'))
      stream!.enqueue(new TextEncoder().encode('id: 13\nevent: issue.updated\ndata: {}\n\n'))
      await waitFor(() => expect(snapshotReads).toBeGreaterThan(readsBeforeMidnight))
      await tick()
      expect(telemetry).toHaveLength(1)

      window.dispatchEvent(new Event('focus'))
      await waitFor(() => expect(telemetry).toHaveLength(2))
      expectServingDaemonPost(telemetry[1])
    })
  })

  describe('completed issue action telemetry', () => {
    for (const action of ['create', 'close'] as const) {
      it.each(['accepted', 'refused'])(`${action} reports outcome %s`, async (result) => {
        const refused = result !== 'accepted'
        history.replaceState(null, '', '/kata?issue=01J00000000000000000000001#direct=1')
        sessionStorage.setItem(
          'kata.web.session.v1',
          JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
        )
        const base = snapshot()
        base.catalog[0]!.project.metadata.role = 'inbox'
        const accepted = {
          ...base,
          selected: {
            state: 'available',
            issue: base.collection[0],
            comments: [],
            labels: [],
            links: [],
            history: [],
          },
        }
        const actionRequests: Request[] = []
        const shownErrors: unknown[] = []
        let writes = 0
        vi.stubGlobal(
          'fetch',
          vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
            const request = requestOf(input, init)
            const path = new URL(request.url).pathname
            if (path === '/api/v1/ui/telemetry') {
              const body = await jsonRecord(request.clone())
              if (body.event === 'error_shown') shownErrors.push(body)
              return telemetryAccepted()
            }
            if (
              request.method === 'POST' &&
              (path.endsWith('/issues') || path.endsWith('/close'))
            ) {
              actionRequests.push(request)
              writes += 1
              return refused
                ? Response.json({ code: 'validation', detail: 'Action refused' }, { status: 422 })
                : Response.json({ changed: true })
            }
            if (path === '/api/v1/ui/daemons')
              return Response.json({
                daemons: [
                  ...daemonRoster().daemons,
                  {
                    id: 'example-remote',
                    url: 'https://daemon.example',
                    auth: 'token',
                    health: 'connected',
                    default: false,
                  },
                ],
              })
            if (path.endsWith('/references'))
              return Response.json({ issues: [], labels: [], owners: [], projects: [] })
            return Response.json(accepted, { headers: { ETag: '"snapshot-1"' } })
          }),
        )
        render(App)
        if (action === 'create') {
          await fireEvent.click(await screen.findByRole('button', { name: 'New task' }))
          await fireEvent.input(await screen.findByRole('textbox', { name: 'Quick capture' }), {
            target: { value: 'Example task' },
          })
          await fireEvent.click(
            within(screen.getByRole('dialog', { name: 'New task' })).getByRole('button', {
              name: 'Add',
            }),
          )
        } else {
          await fireEvent.click(await screen.findByRole('button', { name: 'Complete…' }))
          await fireEvent.input(screen.getByRole('textbox', { name: 'Evidence value' }), {
            target: { value: 'go test ./example' },
          })
          await fireEvent.input(screen.getByRole('textbox', { name: /Completion note/ }), {
            target: { value: 'Completed the requested work and checked the result.' },
          })
          const buttons = screen.getAllByRole('button', { name: 'Complete' })
          await fireEvent.click(buttons[buttons.length - 1]!)
        }
        await waitFor(() => expect(writes).toBe(1))
        if (refused) {
          // The new-task form silences the page banner. The completion form
          // leaves it behind the form, as a refused close from the board does.
          const copies = action === 'create' ? 1 : 2
          await waitFor(() =>
            expect(screen.getAllByText('validation: Action refused')).toHaveLength(copies),
          )
          within(screen.getByRole('dialog')).getByText('validation: Action refused')
          await waitFor(() =>
            expect(shownErrors).toEqual([
              {
                event: 'error_shown',
                properties: {
                  surface: 'web',
                  kind: action === 'create' ? 'issue_created' : 'issue_closed',
                },
              },
            ]),
          )
          await tick()
          expect(screen.getAllByText('validation: Action refused')).toHaveLength(copies)
        } else {
          await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
          expect(shownErrors).toEqual([])
          expect(actionRequests[0]!.headers.get('X-Kata-Surface')).toBe('web')
        }
        expect(actionRequests).toHaveLength(1)
      })
    }
  })

  it('looks up a pasted task ID or qualified ID exactly in the close target', async () => {
    history.replaceState(null, '', '/kata?issue=01J00000000000000000000001')
    const uid = '01JB3Z6V2K8M4Q9T1X5W7Y0RNA'
    const match = (shortID: string, title: string, status = 'open') => ({
      issues: [reference('demo', shortID, title, status)],
      labels: [],
      owners: [],
      projects: [],
    })
    const found: Record<string, string> = {
      bbbb: uid,
      'demo#bbbb': uid,
      [uid.toLowerCase()]: uid,
    }
    const projects = new Set<string | null>()
    const limits = new Set<string | null>()
    const queries = new Set<string | null>()
    const scopes = new Set<string | null>()
    stubShortLink(
      (target) => {
        const ref = target.searchParams.get('ref') ?? ''
        projects.add(target.searchParams.get('project'))
        if (found[ref])
          return Response.json({ issue: { uid: found[ref], project_uid: 'project-b' } })
        return Response.json({}, { status: ref === 'broken' ? 500 : 404 })
      },
      daemonRoster(),
      snapshot(),
      (target) => {
        limits.add(target.searchParams.get('limit'))
        scopes.add(target.searchParams.get('project_uid'))
        if (target.searchParams.get('issue_uid') === uid)
          return Response.json(match('bbbb', 'Login fails on retry', 'closed'))
        const q = target.searchParams.get('q')
        queries.add(q)
        if (q === 'nothing') return Response.json({ issues: [] })
        return Response.json(match('bbxx', `Text match for ${q}`))
      },
    )
    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.click(within(dialog).getByRole('radio', { name: /Duplicate/ }))
    await fireEvent.click(within(dialog).getByRole('button', { name: /^Target issue/ }))
    const paste = (value: string) =>
      fireEvent.input(within(dialog).getByRole('combobox', { name: 'Target issue' }), {
        target: { value },
      })

    const exact = () =>
      waitFor(() =>
        expect(within(dialog).getAllByRole('option')[0]!.textContent).toContain(
          'Login fails on retry',
        ),
      )
    const text = (query: string) =>
      within(dialog).findByRole('option', { name: new RegExp(`Text match for ${query}`) })

    for (const pasted of [uid.toLowerCase(), 'demo#bbbb', 'bbbb']) {
      await paste(pasted)
      await exact()
      await paste('nothing')
      await within(dialog).findByText('No matching tasks')
    }
    await paste(' demo#bb ')
    await text('demo#bb')
    expect(queries).toContain('demo#bb')
    expect(queries).not.toContain(' demo#bb ')
    await paste('broken')
    await within(dialog).findByRole('alert')
    expect([...projects]).toEqual(['01J00000000000000000000002'])
    expect([...limits]).toEqual(['200'])

    // Link search lists the open task's project first too.
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }))
    limits.clear()
    scopes.clear()
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Search tasks: Find task' }))
    await waitFor(() => expect([...scopes]).toEqual(['01J00000000000000000000002', null]))
    expect([...limits]).toEqual(['200'])
  })

  it("lists the closing task's project first, and open tasks before closed ones", async () => {
    history.replaceState(null, '', '/kata?issue=01J00000000000000000000001')
    const own = reference('example-project', 'cccc', 'Own open task')
    const ownClosed = reference('example-project', 'dddd', 'Own closed task', 'closed')
    const other = reference('demo', 'bbbb', 'Other open task')
    const otherClosed = reference('demo', 'eeee', 'Other closed task', 'closed')
    stubShortLink(
      () => Response.json({}, { status: 404 }),
      daemonRoster(),
      snapshot(),
      (target) => {
        const issues = target.searchParams.get('project_uid')
          ? [ownClosed, own]
          : [otherClosed, ownClosed, other, own]
        // The daemon cuts by ID, so closed tasks can fill a search for any status.
        const status = target.searchParams.get('status') ?? 'closed'
        return Response.json({ issues: issues.filter((task) => task.status === status) })
      },
    )
    render(App)
    await fireEvent.click(await screen.findByRole('button', { name: 'Complete…' }))
    const dialog = screen.getByRole('dialog', { name: 'Complete task' })
    await fireEvent.click(within(dialog).getByRole('radio', { name: /Duplicate/ }))
    await fireEvent.click(within(dialog).getByRole('button', { name: /^Target issue/ }))

    await waitFor(() =>
      expect(
        within(dialog)
          .getAllByRole('option')
          .map((option) => option.textContent?.replace(/\s+/g, ' ').trim()),
      ).toEqual([
        expect.stringContaining('Own open task'),
        expect.stringContaining('Own closed task'),
        expect.stringContaining('Other open task'),
        expect.stringContaining('Other closed task'),
      ]),
    )
  })

  it('keeps Complete enabled while a graph toggle loads', async () => {
    const uid = '01J00000000000000000000001'
    history.replaceState(null, '', `/kata?issue=${uid}#direct=1`)
    sessionStorage.setItem(
      'kata.web.session.v1',
      JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
    )
    const base = snapshot()
    let hold = false
    let release: (() => void) | undefined
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = new URL(requestOf(input, init).url)
        if (url.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
        if (url.pathname.endsWith('/recurrences')) return Response.json({ recurrences: [] })
        if (url.pathname.endsWith('/references'))
          return Response.json({ issues: [], labels: [], owners: [], projects: [] })
        if (url.pathname !== '/api/v1/ui/snapshot') return Response.json(daemonRoster())
        const response = Response.json({
          ...base,
          capabilities: { ...base.capabilities, actor_policy: 'request', auth_kind: 'web_local' },
          selected: availableSelection(base.collection[0]),
          ...(url.searchParams.get('include_graph') === 'true'
            ? { graph: { issues: base.collection, links: [], edges: [], unresolved_refs: [] } }
            : {}),
        })
        if (!hold) return response
        return new Promise<Response>((resolve) => {
          release = () => resolve(response)
        })
      }),
    )
    render(App)
    const complete = () => screen.getByRole<HTMLButtonElement>('button', { name: 'Complete…' })
    const graph = () => screen.queryByRole('region', { name: 'Reachable task graph' })
    const toggleGraph = async (graphShown: boolean) => {
      hold = true
      release = undefined
      await fireEvent.click(screen.getByRole('button', { name: 'Graph' }))
      await waitFor(() => expect(release).toBeDefined())
      expect(complete().disabled).toBe(false)
      release!()
      hold = false
      await waitFor(() => expect(graph() !== null).toBe(graphShown))
      expect(complete().disabled).toBe(false)
    }

    await waitFor(() => expect(complete().disabled).toBe(false))
    await toggleGraph(true)
    await toggleGraph(false)
  })

  it('replaces the shell with a visible version mismatch after guarded recovery fails', async () => {
    render(App)
    window.dispatchEvent(new Event('kata:versionMismatch'))

    expect(await screen.findByRole('alert')).not.toBeNull()
    expect(screen.getByRole('heading', { name: 'Kata was updated' })).not.toBeNull()
    expect(screen.getByRole('button', { name: 'Reload' })).not.toBeNull()
  })
})

function availableSelection(issue: ReturnType<typeof snapshot>['collection'][number] | undefined) {
  return {
    state: 'available',
    issue,
    comments: [],
    labels: [],
    links: [],
    recurrences: [],
    history: [],
  }
}

function emptyPage() {
  return Response.json({ ...snapshot(), collection: [] })
}

function snapshot() {
  return {
    contract_version: '2',
    cursor: 12,
    capabilities: {
      writable: true,
      updates: 'poll',
      actor_policy: 'identity',
      token_audit_read: false,
    },
    origin: 'https://daemon.example',
    origin_stable: true,
    catalog: [
      {
        project: {
          active: true,
          id: 7,
          uid: '01J00000000000000000000002',
          name: 'example-project',
          metadata: { area: 'Personal' } as Record<string, unknown>,
          revision: 2,
          created_at: '2026-08-01T09:00:00.000Z',
        },
        stats: { Open: 1, Closed: 0, LastEventAt: '2026-08-01T12:00:00.000Z' },
      },
    ],
    collection: [
      {
        id: 1,
        uid: '01J00000000000000000000001',
        project_id: 7,
        project_uid: '01J00000000000000000000002',
        project_name: 'example-project',
        short_id: 'a1',
        qualified_id: 'example-project#a1',
        title: 'Example issue',
        body: '',
        status: 'open',
        metadata: {},
        revision: 1,
        author: 'user-a',
        labels: [],
        created_at: '2026-08-01T09:00:00.000Z',
        updated_at: '2026-08-01T12:00:00.000Z',
      },
    ],
    collection_links: [],
  }
}

function daemonRoster() {
  return {
    daemons: [
      {
        id: 'example-local',
        url: '',
        default: true,
        auth: 'none',
        health: 'connected',
      },
    ],
  }
}

function stubShortLink(
  resolve: (target: URL) => Response | Promise<Response>,
  roster = daemonRoster(),
  data = snapshot(),
  references: (target: URL) => Response = () =>
    Response.json({ issues: [], labels: [], owners: [], projects: [] }),
): URL[] {
  sessionStorage.setItem(
    'kata.web.session.v1',
    JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
  )
  const snapshots: URL[] = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const target = new URL(requestOf(input, init).url)
      if (target.pathname === '/api/v1/ui/daemons') return Response.json(roster)
      if (target.pathname === '/api/v1/ui/telemetry') return telemetryAccepted()
      if (target.pathname.endsWith('/api/v1/ui/issue-reference')) return resolve(target)
      if (target.pathname.endsWith('/api/v1/ui/references')) return references(target)
      if (target.pathname.endsWith('/api/v1/ui/snapshot')) {
        snapshots.push(target)
        const selected = target.searchParams.has('selected_issue_uid')
          ? { selected: availableSelection(data.collection[0]) }
          : {}
        return Response.json({ ...data, ...selected }, { headers: { ETag: '"snapshot-1"' } })
      }
      return Response.json({}, { status: 404 })
    }),
  )
  return snapshots
}

async function setPriority(from: string, to: string) {
  await fireEvent.click(await screen.findByRole('button', { name: `Priority: ${from}` }))
  await fireEvent.click(await screen.findByRole('menuitemradio', { name: to }))
}

async function addLabel(label: string) {
  const add = await screen.findByRole<HTMLButtonElement>('button', { name: 'Add label' })
  await waitFor(() => expect(add.disabled).toBe(false))
  await fireEvent.click(add)
  const input = await screen.findByRole('textbox', { name: 'New label' })
  await fireEvent.input(input, { target: { value: label } })
  await fireEvent.keyDown(input, { key: 'Enter' })
}

async function pickScheduledDay(day: RegExp) {
  const edit = await screen.findByRole<HTMLButtonElement>('button', { name: /^Edit scheduled:/ })
  await waitFor(() => expect(edit.disabled).toBe(false))
  await fireEvent.click(edit)
  await fireEvent.click(screen.getByRole('gridcell', { name: day }))
}

// Serves one open task whose every write raises its revision, and holds each
// list read after the first save is answered until released. A held read answers with the
// task as it was when the read arrived.
function stubTaskEdits(
  hooks: {
    taskRead?: () => Response | Promise<Response> | undefined
    write?: () => Promise<void | Response>
    path?: string
    fields?: Record<string, unknown>
  } = {},
) {
  history.replaceState(null, '', hooks.path ?? '/kata?issue=01J00000000000000000000001')
  sessionStorage.setItem(
    'kata.web.session.v1',
    JSON.stringify({ session: 'tab-session', csrf: 'tab-csrf' }),
  )
  const data = snapshot()
  const task = data.collection[0]!
  Object.assign(task, {
    priority: 2,
    labels: ['bug'],
    metadata: { scheduled_on: '2027-01-15' },
    scheduled_on_date: '2027-01-15',
    ...hooks.fields,
  })
  data.collection.push({
    ...structuredClone(task),
    id: 2,
    uid: '01J00000000000000000000003',
    short_id: 'b2',
    qualified_id: 'example-project#b2',
    title: 'Second issue',
  })
  const writes: Request[] = []
  const taskReads: URL[] = []
  let saved = false
  const { promise: held, resolve: release } = Promise.withResolvers<void>()
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = requestOf(input, init)
      const target = new URL(request.url)
      if (target.pathname.endsWith('/api/v1/ui/daemons')) return Response.json(daemonRoster())
      if (target.pathname.endsWith('/api/v1/ui/telemetry')) return telemetryAccepted()
      if (target.pathname.endsWith('/api/v1/ui/references'))
        return Response.json({ issues: [], labels: [], owners: [], projects: [] })
      if (request.method !== 'GET') {
        writes.push(request)
        const failure = await hooks.write?.()
        if (failure) return failure
        data.cursor += 1
        task.revision += 1
        if (target.pathname.endsWith('/actions/priority')) Object.assign(task, { priority: 1 })
        if (target.pathname.endsWith('/labels/needs-review'))
          task.labels = task.labels.filter((label) => label !== 'needs-review')
        if (target.pathname.endsWith('/labels')) {
          const { label } = await jsonRecord(request.clone())
          task.labels = [...task.labels, String(label) as never]
        }
        if (target.pathname.endsWith('/metadata')) {
          const { patch } = await jsonRecord(request.clone())
          Object.assign(task.metadata, patch)
          Object.assign(task, { scheduled_on_date: (task.metadata as never)['scheduled_on'] })
        }
        saved = true
        return Response.json({ changed: true, issue: task })
      }
      if (!target.pathname.endsWith('/api/v1/ui/snapshot'))
        return Response.json({}, { status: 404 })
      const oneTask = target.searchParams.get('limit') === '1'
      if (oneTask) {
        taskReads.push(target)
        const answer = hooks.taskRead?.()
        if (answer) return answer
      }
      const uid = target.searchParams.get('selected_issue_uid')
      const selected = data.collection.find((issue) => issue.uid === uid)
      const labels = (selected?.labels ?? []).map((label) => ({
        issue_id: selected!.id,
        label,
        author: 'user-a',
        created_at: task.created_at,
      }))
      const answer = JSON.stringify({
        ...data,
        ...(target.searchParams.get('include_graph') === 'true'
          ? { graph: { issues: data.collection, links: [], edges: [], unresolved_refs: [] } }
          : {}),
        ...(selected ? { selected: { ...availableSelection(selected), labels } } : {}),
      })
      const headers = { 'Content-Type': 'application/json', ETag: `"snapshot-${data.cursor}"` }
      if (!oneTask && saved) await held
      return new Response(answer, { headers })
    }),
  )
  return {
    capabilities: data.capabilities,
    writes,
    taskReads,
    saved: () => saved,
    releaseList: () => release(),
  }
}

function shortLinkResolved(): Response {
  return Response.json({
    issue: { uid: '01J00000000000000000000001', project_uid: '01J00000000000000000000002' },
  })
}

function requestOf(input: RequestInfo | URL, init?: RequestInit): Request {
  return input instanceof Request
    ? input
    : new Request(new URL(String(input), window.location.origin), init)
}

function telemetryAccepted(): Response {
  return Response.json({ status: 'queued' }, { status: 202 })
}
