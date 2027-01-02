import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import { afterEach, describe, expect, test, vi } from 'vitest'

vi.mock('../lib/kata/projection', async (importOriginal) => {
  const original = await importOriginal<typeof import('../lib/kata/projection')>()
  return { ...original, normalizeKataUISnapshot: vi.fn(original.normalizeKataUISnapshot) }
})

const mount = vi.hoisted(() => ({ path: '/kata' }))
vi.mock('../lib/applicationBase', async (importOriginal) => {
  const original = await importOriginal<typeof import('../lib/applicationBase')>()
  return { ...original, applicationRoutePath: () => mount.path }
})

import { setGeneratedFetch } from '../lib/api/client'
import { clearSessionCredentials, sessionStorageKey } from '../lib/auth/session'
import { normalizeKataUISnapshot } from '../lib/kata/projection'
import { TaskDrafts } from '../lib/kata/taskDrafts'
import type { WebDaemonInfo } from '../lib/daemons/client'
import type { MutationContext, MutationResult } from '../lib/mutations/controller'
import type { KataRoute, SettingsSection, ShareableFilters } from '../lib/router'
import { defaultPreferences, type Preferences } from '../lib/state/preferences'
import type { UISnapshot } from '../lib/state/snapshot'
import AppShell from './AppShell.svelte'
import { requestJSON, requestURL } from '../test/fetch'

type AppRoute = Exclude<KataRoute, { kind: 'route-error' }>

const emptyFilters = () => ({ status: [], owner: [], label: [], relationship: [] })

function projectSyncFetch(
  syncFetch: typeof fetch = async () => Response.json({ statuses: [] }),
): typeof fetch {
  return (url, init) =>
    requestURL(url).includes('/recurrences')
      ? Promise.resolve(Response.json({ recurrences: [] }))
      : syncFetch(url, init)
}

function syncedProjectFetch(
  overrides: { pending_push_count?: number; has_sync_error?: boolean } = {},
): typeof fetch {
  return projectSyncFetch(async () =>
    Response.json({
      statuses: [
        {
          project_id: 7,
          project_uid: '01J00000000000000000000002',
          project_name: 'example-project',
          enabled: true,
          role: 'spoke',
          pending_push_count: 0,
          ...overrides,
        },
      ],
    }),
  )
}

describe('AppShell', () => {
  afterEach(() => {
    cleanup()
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
    vi.useRealTimers()
  })

  describe('search by meaning', () => {
    const projectUID = '01J00000000000000000000002'
    const filters = { status: [], owner: [], label: [], relationship: [] }

    function renderSearch(route: AppRoute) {
      const current = snapshot()
      current.capabilities.search_by_meaning = true
      const onNavigate = vi.fn<(route: AppRoute) => void>()
      const props = {
        route,
        snapshot: current,
        loading: false,
        ...mutationProps(),
        onNavigate,
        onCreateProject: vi.fn(async () => ({ changed: true })),
      }
      const view = render(AppShell, { props })
      // Types into the search box and leaves the requested snapshot pending.
      const type = async (value: string) => {
        const box = screen.getByRole<HTMLInputElement>('searchbox', { name: 'Search tasks' })
        await fireEvent.input(box, { target: { value } })
        const requestedRoute = onNavigate.mock.lastCall![0]
        await view.rerender({ ...props, loading: true, requestedRoute })
        expect(box.value).toBe(value)
        return requestedRoute
      }
      return { type, onNavigate, props, view }
    }

    test('widens a project search to every project and stays there when cleared', async () => {
      const route: AppRoute = { kind: 'kata', projectUID, graph: false, filters }
      const { type } = renderSearch(route)
      const widened = {
        kind: 'kata',
        view: 'all-open',
        graph: false,
        filters: { ...filters, text: 'st' },
      }

      await type('s')
      expect(await type('st')).toEqual(widened)
      expect(await type('')).toEqual({ ...widened, filters })
    })

    test('keeps the status it added from Logbook when cleared', async () => {
      const route: AppRoute = { kind: 'kata', view: 'logbook', graph: false, filters }
      const { type } = renderSearch(route)

      expect(await type('s')).toMatchObject({
        view: 'all-open',
        filters: { status: ['all'], text: 's' },
      })
      expect((await type('')).filters.status).toEqual(['all'])
    })

    test('keeps an explicit All status when a search restored from history is cleared', async () => {
      const chosen: AppRoute = {
        kind: 'kata',
        view: 'all-open',
        graph: false,
        filters: { ...filters, status: ['all'] },
      }
      const { type, props, view } = renderSearch(chosen)
      const searched = await type('s')

      const logbook: AppRoute = { kind: 'kata', view: 'logbook', graph: false, filters }
      await view.rerender({ ...props, route: logbook, requestedRoute: undefined, loading: false })
      await type('t')

      // Back to the first search.
      await view.rerender({ ...props, route: searched, requestedRoute: undefined, loading: false })
      expect((await type('')).filters.status).toEqual(['all'])
    })

    test('keeps an explicit All status when a label changes after a Logbook search', async () => {
      const route: AppRoute = { kind: 'kata', view: 'logbook', graph: false, filters }
      const { type, onNavigate, props, view } = renderSearch(route)
      await type('s')

      // Back to an All open address that chose All itself.
      const restored: AppRoute = {
        kind: 'kata',
        view: 'all-open',
        graph: false,
        filters: { ...filters, status: ['all'] },
      }
      await view.rerender({ ...props, route: restored, requestedRoute: undefined, loading: false })
      await fireEvent.click(screen.getByRole('button', { name: 'Filter' }))
      await fireEvent.input(screen.getByLabelText('Label'), { target: { value: 'bug' } })

      expect(onNavigate.mock.lastCall![0].filters).toMatchObject({
        status: ['all'],
        label: ['bug'],
      })
    })
  })

  describe('board layout', () => {
    const projectUID = '01J00000000000000000000002'
    const filters = { status: [], owner: [], label: [], relationship: [] }

    test('switches a project list to its board from the layout control', async () => {
      const onNavigate = vi.fn()
      render(AppShell, {
        props: {
          route: { kind: 'kata', projectUID, graph: false, filters },
          snapshot: snapshot(),
          loading: false,
          ...mutationProps(),
          onNavigate,
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      await fireEvent.click(
        within(screen.getByRole('radiogroup', { name: 'Layout' })).getByRole('radio', {
          name: 'Board',
        }),
      )

      expect(onNavigate).toHaveBeenCalledWith({
        kind: 'kata',
        projectUID,
        graph: false,
        board: true,
        filters,
      })
    })

    test.each([
      ['a closed status', { status: ['closed'] }],
      ['two owners', { owner: ['nobody-a', 'nobody-b'] }],
      ['two labels', { label: ['nolabel-a', 'nolabel-b'] }],
      ['a relationship', { relationship: ['blocked'] }],
    ])('says nothing matched when %s hides every task', (_name, filter) => {
      const current = snapshot()
      current.collection = []
      render(AppShell, {
        props: {
          route: { kind: 'kata', projectUID, graph: false, filters: { ...filters, ...filter } },
          snapshot: current,
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      expect(screen.getByText('No tasks match')).toBeTruthy()
    })

    test('offers the board only where it shows the same tasks', () => {
      render(AppShell, {
        props: {
          route: { kind: 'kata', view: 'attention', graph: false, filters },
          snapshot: snapshot(),
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      expect(screen.queryByRole('radiogroup', { name: 'Layout' })).toBeNull()
    })

    test('titles a board across projects by what it shows, closed tasks included', () => {
      render(AppShell, {
        props: {
          route: { kind: 'kata', view: 'all-open', graph: false, board: true, filters },
          snapshot: snapshot(),
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      expect(screen.getByRole('heading', { level: 2, name: 'All tasks' })).toBeTruthy()
    })

    test('shows the four Kata states and leaves labels as labels', () => {
      const current = snapshot()
      current.catalog[0]!.project.metadata = { board_columns: ['review'] }
      current.collection[0]!.labels = ['review']
      render(AppShell, {
        props: {
          route: { kind: 'kata', projectUID, graph: false, board: true, filters },
          snapshot: current,
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      const board = screen.getByRole('region', { name: 'Issue board' })
      expect(
        within(board)
          .getAllByRole('region')
          .map((region) => region.getAttribute('aria-label')),
      ).toEqual([
        'Open, 1 card',
        'In progress, 0 cards',
        'Needs attention, 0 cards',
        'Closed, 0 cards',
      ])
      expect(screen.queryByRole('button', { name: /^(Collapse|Expand) all tasks$/ })).toBeNull()
      expect(screen.queryByRole('button', { name: 'Edit board columns' })).toBeNull()
    })

    test('drops a half-typed board card when the project changes', async () => {
      const current = snapshot()
      current.catalog.push({
        ...current.catalog[0]!,
        project: {
          ...current.catalog[0]!.project,
          id: 8,
          uid: '01J00000000000000000000003',
          name: 'other-project',
        },
      })
      const onCreateBoardIssue = vi.fn(async () => true)
      const props = {
        snapshot: current,
        loading: false,
        ...mutationProps(),
        onCreateBoardIssue,
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      }
      const view = render(AppShell, {
        props: {
          ...props,
          route: { kind: 'kata', projectUID, graph: false, board: true, filters },
        },
      })
      const open = () => screen.getByRole('region', { name: /^Open,/ })
      await fireEvent.click(within(open()).getByRole('button', { name: 'Add card to Open' }))
      await fireEvent.input(within(open()).getByRole('textbox', { name: 'New card in Open' }), {
        target: { value: 'Meant for example-project' },
      })

      await view.rerender({
        ...props,
        route: {
          kind: 'kata',
          projectUID: '01J00000000000000000000003',
          graph: false,
          board: true,
          filters,
        },
      })

      expect(within(open()).queryByRole('textbox', { name: 'New card in Open' })).toBeNull()
      expect(onCreateBoardIssue).not.toHaveBeenCalled()
    })

    async function addFilteredCard(overrides: Partial<ShareableFilters>, cardTitle: string) {
      const onNavigate = vi.fn()
      render(AppShell, {
        props: {
          route: {
            kind: 'kata',
            projectUID,
            graph: false,
            board: true,
            filters: { ...filters, ...overrides },
          },
          snapshot: snapshot(),
          loading: false,
          ...mutationProps(),
          onCreateBoardIssue: vi.fn(async () => true),
          onNavigate,
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })
      const open = () => screen.getByRole('region', { name: /^Open,/ })
      await fireEvent.click(within(open()).getByRole('button', { name: 'Add card to Open' }))
      const title = within(open()).getByRole('textbox', { name: 'New card in Open' })
      await fireEvent.input(title, { target: { value: cardTitle } })
      await fireEvent.keyDown(title, { key: 'Enter' })
      return { open, onNavigate }
    }

    test('shows a new card matching every search word', async () => {
      await addFilteredCard({ text: 'muller card' }, 'New Müller card')

      await screen.findByText('Added New Müller card to Open.')
    })

    test('keeps letters search treats as different apart for a new card', async () => {
      const { open } = await addFilteredCard({ text: 'и' }, 'Зайка')

      await within(open()).findByText('Added Зайка, but the current filters hide it.')
    })

    test('says a card added under a label filter is hidden, and clears the filters', async () => {
      const { open, onNavigate } = await addFilteredCard({ label: ['bug'] }, 'Unlabelled card')

      await within(open()).findByText('Added Unlabelled card, but the current filters hide it.')
      await fireEvent.click(within(open()).getByRole('button', { name: 'Clear filters' }))
      expect(onNavigate.mock.lastCall?.[0]).toMatchObject({
        projectUID,
        board: true,
        filters: { label: [], owner: [], relationship: [] },
      })
    })

    test('says a card added while viewing Closed is hidden, and clearing shows open cards', async () => {
      const { open, onNavigate } = await addFilteredCard(
        { status: ['closed'] },
        'Card added while viewing Closed',
      )

      await within(open()).findByText(
        'Added Card added while viewing Closed, but the current filters hide it.',
      )
      await fireEvent.click(within(open()).getByRole('button', { name: 'Clear filters' }))
      // An empty status is the board's default, All, which shows the new open card.
      expect(onNavigate.mock.lastCall?.[0]).toMatchObject({ filters: { status: [] } })
    })

    test('warns before a board card that blocks open tasks is moved to Closed', async () => {
      const current = snapshot()
      const blockerUID = '01J00000000000000000000001' // the fixture's Example issue
      // Blocks one open task the board shows nothing of, and one closed task.
      const link = (toUID: string, toStatus: string, id: number) => ({
        id,
        from_issue_id: 1,
        from_issue_uid: blockerUID,
        from_qualified_id: 'example-project#a1',
        from_status: 'open',
        to_issue_id: 100 + id,
        to_issue_uid: toUID,
        to_qualified_id: `example-project#d${id}`,
        to_status: toStatus,
        type: 'blocks',
        author: 'user-a',
        created_at: '2026-08-01T12:00:00.000Z',
      })
      current.collection_links = [
        link('01J0000000000000000000000D', 'open', 1),
        link('01J0000000000000000000000E', 'closed', 2),
      ]
      render(AppShell, {
        props: {
          route: { kind: 'kata', projectUID, graph: false, board: true, filters },
          snapshot: current,
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      await fireEvent.click(screen.getByRole('button', { name: 'Actions for Example issue' }))
      await fireEvent.click(screen.getByRole('menuitem', { name: 'Move to Closed' }))

      const dialog = await screen.findByRole('dialog', { name: 'Complete task' })
      expect(within(dialog).getByText(/1 open task\s+loses this blocker\./)).toBeTruthy()
    })

    test('opens a clicked card in place on the board', async () => {
      const onNavigate = vi.fn()
      render(AppShell, {
        props: {
          route: { kind: 'kata', projectUID, graph: false, board: true, filters },
          snapshot: snapshot(),
          loading: false,
          ...mutationProps(),
          onNavigate,
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      await fireEvent.click(screen.getByRole('button', { name: 'Example issue' }))

      expect(onNavigate).toHaveBeenCalledWith(
        expect.objectContaining({
          projectUID,
          issueUID: '01J00000000000000000000001',
          board: true,
        }),
      )
    })

    test('does not mark Inbox as current on the board across all projects', () => {
      render(AppShell, {
        props: {
          route: { kind: 'kata', graph: false, board: true, filters },
          snapshot: snapshot(),
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      const navigation = screen.getByRole('region', { name: 'Kata navigation' })
      // The sidebar shows the current view with its active class.
      expect(within(navigation).getByRole('button', { name: /Inbox/ }).classList).not.toContain(
        'active',
      )
    })

    test('shows the server count of closed issues and asks for the next page', async () => {
      const current = snapshot()
      current.closed_total = 45
      current.collection = Array.from({ length: 30 }, (_, n) => ({
        ...current.collection[0]!,
        id: 100 + n,
        uid: `01J000000000000000000001${String(n).padStart(2, '0')}`,
        short_id: `c${n}`,
        title: `Closed ${n}`,
        status: 'closed' as const,
        closed_at: '2026-08-01T12:00:00.000Z',
      }))
      const onShowMoreBoardDone = vi.fn()
      render(AppShell, {
        props: {
          route: { kind: 'kata', projectUID, graph: false, board: true, filters },
          snapshot: current,
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
          onShowMoreBoardDone,
        },
      })

      expect(screen.getByRole('region', { name: 'Closed, 45 cards' })).toBeTruthy()
      await fireEvent.click(screen.getByRole('button', { name: 'Show 15 more' }))
      expect(onShowMoreBoardDone).toHaveBeenCalledOnce()
    })

    test('uses the same four columns on the all-projects board', () => {
      const current = snapshot()
      current.catalog.push({
        project: {
          ...current.catalog[0]!.project,
          id: 8,
          uid: '01J00000000000000000000009',
          name: 'example-peer',
        },
        stats: { Open: 1, Closed: 0, LastEventAt: '2026-08-01T12:00:00.000Z' },
      })
      current.collection.push({
        ...current.collection[0]!,
        id: 2,
        uid: '01J00000000000000000000010',
        project_id: 8,
        project_uid: '01J00000000000000000000009',
        project_name: 'example-peer',
        title: 'Peer issue',
        owner: 'agent-a',
      })
      render(AppShell, {
        props: {
          route: { kind: 'kata', view: 'all-open', graph: false, board: true, filters },
          snapshot: current,
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      expect(
        within(screen.getByRole('region', { name: 'In progress, 1 card' })).getByText('Peer issue'),
      ).toBeTruthy()
      expect(
        within(screen.getByRole('region', { name: 'Open, 1 card' })).getByText('Example issue'),
      ).toBeTruthy()
    })

    test('switches cards to compact from the Display menu and remembers it', async () => {
      const onPreferencesChange = vi.fn()
      render(AppShell, {
        props: {
          route: { kind: 'kata', projectUID, graph: false, board: true, filters },
          snapshot: snapshot(),
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
          onPreferencesChange,
        },
      })

      // The board keeps its options in the same Display menu as the list.
      await fireEvent.click(screen.getByRole('button', { name: 'Display' }))
      await fireEvent.click(
        within(screen.getByRole('radiogroup', { name: 'Cards' })).getByRole('radio', {
          name: 'Compact',
        }),
      )

      expect(onPreferencesChange).toHaveBeenCalledWith(
        expect.objectContaining({ boardCompact: true }),
      )
    })

    test("turns highlights for other people's changes off from the Display menu", async () => {
      const onPreferencesChange = vi.fn()
      render(AppShell, {
        props: {
          route: { kind: 'kata', projectUID, graph: false, board: true, filters },
          snapshot: snapshot(),
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
          onPreferencesChange,
        },
      })

      await fireEvent.click(screen.getByRole('button', { name: 'Display' }))
      const toggle = screen.getByRole('checkbox', { name: 'Highlight changes by others' })
      expect((toggle as HTMLInputElement).checked).toBe(true)
      await fireEvent.click(toggle)

      expect(onPreferencesChange).toHaveBeenCalledWith(
        expect.objectContaining({ boardHighlightRemote: false }),
      )
    })

    test('locks board writes while another change is saving', () => {
      render(AppShell, {
        props: {
          route: { kind: 'kata', projectUID, graph: false, board: true, filters },
          snapshot: snapshot(),
          loading: false,
          ...mutationProps({ mutationPending: true }),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      expect(
        screen.getByRole('button', { name: 'Actions for Example issue' }).hasAttribute('disabled'),
      ).toBe(true)
    })

    test('remembers a collapsed Closed column', async () => {
      const onPreferencesChange = vi.fn()
      render(AppShell, {
        props: {
          route: { kind: 'kata', projectUID, graph: false, board: true, filters },
          snapshot: snapshot(),
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
          onPreferencesChange,
        },
      })

      await fireEvent.click(screen.getByRole('button', { name: 'Collapse Closed' }))

      expect(onPreferencesChange).toHaveBeenCalledWith(
        expect.objectContaining({ collapsedBoardColumns: ['done'] }),
      )
    })

    function snapshotWithSubtask() {
      const current = snapshot()
      const parent = current.collection[0]!
      const child = {
        ...parent,
        id: 2,
        uid: '01J00000000000000000000003',
        short_id: 'a2',
        qualified_id: 'example-project#a2',
        title: 'Fix the parser',
      }
      current.collection.push(child)
      current.collection_links = [
        {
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
        },
      ]
      return { current, parent }
    }

    test('folds every board parent and expands nested parents without changing other boards', async () => {
      const { current, parent } = snapshotWithSubtask()
      const child = current.collection[1]!
      const leaf = {
        ...child,
        id: 3,
        uid: '01J00000000000000000000004',
        short_id: 'a3',
        qualified_id: 'example-project#a3',
        title: 'Parse dates',
      }
      current.collection.push(leaf)
      current.collection_links.push({
        ...current.collection_links[0]!,
        id: 2,
        from_issue_id: leaf.id,
        from_issue_uid: leaf.uid,
        from_qualified_id: leaf.qualified_id,
        to_issue_id: child.id,
        to_issue_uid: child.uid,
        to_qualified_id: child.qualified_id,
      })
      const preferences = {
        ...defaultPreferences,
        collapsedBoardParents: ['another-project-parent'],
      }
      const onPreferencesChange = vi.fn<(next: Preferences) => void>()
      const view = render(AppShell, {
        props: {
          route: { kind: 'kata', projectUID, graph: false, board: true, filters },
          snapshot: current,
          preferences,
          onPreferencesChange,
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      await fireEvent.click(screen.getByRole('button', { name: 'Collapse all tasks' }))
      const saved = onPreferencesChange.mock.lastCall![0]
      expect(new Set(saved.collapsedBoardParents)).toEqual(
        new Set(['another-project-parent', parent.uid, child.uid]),
      )
      await view.rerender({ preferences: saved })
      expect(screen.queryByText(leaf.title)).toBeNull()

      await fireEvent.click(screen.getByRole('button', { name: 'Expand all tasks' }))
      expect(onPreferencesChange.mock.lastCall![0]).toEqual(preferences)
      await view.rerender({ preferences })
      expect(screen.getByText(leaf.title)).toBeTruthy()
    })

    test('shows matching subtasks until the label filter clears', async () => {
      const onPreferencesChange = vi.fn()
      const { current, parent } = snapshotWithSubtask()
      parent.labels = ['bug']
      current.collection[1]!.labels = ['bug']
      const route: AppRoute = { kind: 'kata', projectUID, graph: false, board: true, filters }
      const view = render(AppShell, {
        props: {
          route: { ...route, filters: { ...filters, label: ['bug'] } },
          snapshot: current,
          onPreferencesChange,
          preferences: { ...defaultPreferences, collapsedBoardParents: [parent.uid] },
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      expect(screen.getByText('Fix the parser')).toBeTruthy()
      expect(screen.queryByRole('button', { name: /^(Collapse|Expand) all tasks$/ })).toBeNull()
      await view.rerender({ route })
      expect(screen.queryByText('Fix the parser')).toBeNull()

      await fireEvent.click(screen.getByRole('button', { name: /^Show .* subtasks? of/ }))
      expect(onPreferencesChange).toHaveBeenCalledWith(
        expect.objectContaining({ collapsedBoardParents: [] }),
      )
    })

    test('adds a card to the project from the Open column', async () => {
      const onCreateBoardIssue = vi.fn(async () => true)
      render(AppShell, {
        props: {
          route: { kind: 'kata', projectUID, graph: false, board: true, filters },
          snapshot: snapshot(),
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
          onCreateBoardIssue,
        },
      })

      await fireEvent.click(screen.getByRole('button', { name: 'Add card to Open' }))
      const input = screen.getByRole('textbox', { name: 'New card in Open' })
      await fireEvent.input(input, { target: { value: 'Draft the announcement' } })
      await fireEvent.keyDown(input, { key: 'Enter' })

      expect(onCreateBoardIssue).toHaveBeenCalledWith(7, 'Draft the announcement', false)
    })

    test('offers no add-card on the all-projects board or without write access', () => {
      render(AppShell, {
        props: {
          route: { kind: 'kata', view: 'all-open', graph: false, board: true, filters },
          snapshot: snapshot(),
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
          onCreateBoardIssue: vi.fn(async () => true),
        },
      })
      expect(screen.queryByRole('button', { name: /^Add card/ })).toBeNull()
      cleanup()

      const readOnly = snapshot()
      readOnly.capabilities.writable = false
      render(AppShell, {
        props: {
          route: { kind: 'kata', projectUID, graph: false, board: true, filters },
          snapshot: readOnly,
          loading: false,
          readOnly: true,
          ...mutationProps({ canMutate: false }),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
          onCreateBoardIssue: vi.fn(async () => true),
        },
      })
      expect(screen.queryByRole('button', { name: /^Add card/ })).toBeNull()
    })

    test('keeps the board when another project is chosen in the sidebar', async () => {
      const onNavigate = vi.fn()
      render(AppShell, {
        props: {
          route: { kind: 'kata', view: 'all-open', graph: false, board: true, filters },
          snapshot: snapshot(),
          loading: false,
          ...mutationProps(),
          onNavigate,
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      await fireEvent.click(
        within(screen.getByRole('region', { name: 'Kata navigation' })).getByRole('button', {
          name: /example-project/,
        }),
      )

      expect(onNavigate).toHaveBeenCalledWith(expect.objectContaining({ projectUID, board: true }))
      await fireEvent.click(screen.getByRole('button', { name: 'Scheduled' }))
      expect(onNavigate).toHaveBeenLastCalledWith({
        kind: 'kata',
        view: 'scheduled',
        graph: false,
        filters,
      })
    })
  })

  test('advances Updated labels while the task snapshot stays unchanged', async () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-08-01T12:00:16Z'))
    const current = snapshot()
    current.collection[0]!.updated_at = '2026-08-01T12:00:16Z'
    current.catalog[0]!.project.metadata = { role: 'inbox' }
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'inbox',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: current,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    expect(screen.getByText('now')).not.toBeNull()
    const normalizations = vi.mocked(normalizeKataUISnapshot).mock.calls.length
    expect(normalizations).toBeGreaterThan(0)
    await vi.advanceTimersByTimeAsync(45_000)
    expect(screen.getByText('1m')).not.toBeNull()
    expect(normalizeKataUISnapshot).toHaveBeenCalledTimes(normalizations)
  })

  test('moves a scheduled task into Inbox at midnight without a new snapshot', async () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date(2026, 7, 1, 23, 59, 59))
    const current = snapshot()
    current.catalog[0]!.project.metadata = { role: 'inbox' }
    current.collection[0]!.metadata = { scheduled_on: '2026-08-02' }
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'inbox',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: current,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    expect(screen.queryByRole('button', { name: /Example issue/ })).toBeNull()
    const normalizations = vi.mocked(normalizeKataUISnapshot).mock.calls.length
    expect(normalizations).toBeGreaterThan(0)
    await vi.advanceTimersByTimeAsync(1000)
    expect(screen.getByRole('button', { name: /Example issue/ })).not.toBeNull()
    expect(normalizeKataUISnapshot).toHaveBeenCalledTimes(normalizations)
  })

  test('identifies the current browser hub when a connection needs attention', () => {
    vi.stubGlobal('location', new URL('https://daemon.example/workspace?token=never-display'))
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: snapshot(),
        loading: false,
        readOnly: true,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    const summary = screen.getByRole('status', { name: 'Active connection' })
    expect(summary.textContent).toContain('Hub: daemon.example')
    expect(summary.textContent).not.toContain('Local daemon')
    expect(summary.textContent).not.toContain('never-display')
  })

  test('keeps project sync in the header for project members and during reload', async () => {
    setGeneratedFetch(syncedProjectFetch())
    const current = snapshot()
    const props = {
      route: {
        kind: 'kata' as const,
        projectUID: current.catalog[0]!.project.uid,
        graph: false,
        filters: { status: [], owner: [], label: [], relationship: [] },
      },
      snapshot: current,
      loading: false,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const view = render(AppShell, { props })
    const chip = await screen.findByRole('button', { name: 'No changes to send' })
    expect(chip.closest('header')).not.toBeNull()
    const readOnly = snapshot()
    readOnly.capabilities.writable = false
    await view.rerender({
      ...props,
      snapshot: readOnly,
      readOnly: true,
      ...mutationProps({ canMutate: false }),
    })
    expect(screen.getByRole('button', { name: 'No changes to send' })).not.toBeNull()
    await view.rerender({ ...props, loading: true })
    expect(screen.getByRole('button', { name: 'No changes to send' })).not.toBeNull()
  })

  test.each([false, true])(
    'shows a failing GitHub sync in the header (board %s)',
    async (board) => {
      setGeneratedFetch(
        projectSyncFetch(async (url) =>
          requestURL(url).includes('/issue-sync/')
            ? Response.json({
                status: {
                  provider: 'github',
                  enabled: true,
                  state: 'enabled',
                  last_error: 'Bad credentials',
                },
              })
            : Response.json({ statuses: [] }),
        ),
      )
      const current = snapshot()
      render(AppShell, {
        props: {
          route: {
            kind: 'kata',
            projectUID: current.catalog[0]!.project.uid,
            graph: false,
            ...(board ? { board: true as const } : {}),
            filters: { status: [], owner: [], label: [], relationship: [] },
          },
          snapshot: current,
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      const chip = await screen.findByRole('button', { name: /GitHub sync failed/ })
      expect(chip.closest('header')).not.toBeNull()
    },
  )

  test('explains a read-only credential at each blocked write control', async () => {
    const current = snapshot()
    current.capabilities.writable = false
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: current,
        loading: false,
        readOnly: true,
        ...mutationProps({ canMutate: false }),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    expect(screen.getByRole('status', { name: 'Active connection' }).textContent).toContain(
      'Credential: Read-only',
    )
    expect(screen.queryByText('This Kata session is read-only.')).toBeNull()

    const reason = 'This credential is read-only.'
    const newTask = screen.getByRole('button', { name: 'New task', description: reason })
    expect(newTask.getAttribute('aria-disabled')).toBe('true')
    newTask.focus()
    expect(document.activeElement).toBe(newTask)
    expect((await screen.findByRole('tooltip')).textContent?.trim()).toBe(reason)
    await fireEvent.click(newTask)
    expect(screen.queryByRole('textbox', { name: 'Quick capture' })).toBeNull()
    expect(screen.queryByRole('button', { name: /Use example-project as Inbox/ })).toBeNull()

    const newProject = screen.getByRole('button', { name: 'New project', description: reason })
    expect(newProject.getAttribute('aria-disabled')).toBe('true')
    await fireEvent.click(newProject)
    expect(screen.queryByRole('textbox', { name: 'New project name' })).toBeNull()
  })

  test('reports stale data in the connection summary and at blocked write controls', () => {
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: snapshot(),
        loading: false,
        stale: true,
        ...mutationProps({ canMutate: false }),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    const summary = screen.getByRole('status', { name: 'Active connection' })
    expect(summary.textContent).toContain('Workspace data may be out of date. Editing is paused.')
    const reason = 'Editing is paused while workspace data may be out of date.'
    expect(
      screen
        .getByRole('button', { name: 'New task', description: reason })
        .getAttribute('aria-disabled'),
    ).toBe('true')
    expect(screen.getByRole('button', { name: 'New project', description: reason })).not.toBeNull()
  })

  test('mobile New task controls share one blocked-reason description', async () => {
    vi.stubGlobal('matchMedia', (media: string) => ({
      matches: true,
      media,
      addEventListener() {},
      removeEventListener() {},
    }))
    const current = snapshot()
    current.capabilities.writable = false
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: current,
        loading: false,
        readOnly: true,
        ...mutationProps({ canMutate: false }),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Open navigation' }))
    const controls = screen.getAllByRole('button', {
      name: 'New task',
      description: 'This credential is read-only.',
    })
    expect(controls).toHaveLength(3)
    const id = controls[0]!.getAttribute('aria-describedby')!
    expect(controls.every((control) => control.getAttribute('aria-describedby') === id)).toBe(true)
    expect(document.querySelectorAll(`[id="${id}"]`)).toHaveLength(1)
  })

  test('does not read cron for an issue-scoped credential that opens the Cron route', async () => {
    const requested: string[] = []
    setGeneratedFetch(async (input) => {
      requested.push(requestURL(input))
      return Response.json({ jobs: [], runs: [], last_runs: {}, statuses: [] })
    })
    const current = snapshot()
    current.capabilities.scope = {
      kind: 'issue_subtree',
      project_uid: current.catalog[0]!.project.uid,
      root_issue_uid: current.collection[0]!.uid,
    }
    render(AppShell, {
      props: {
        route: { kind: 'kata', view: 'cron', graph: false, filters: emptyFilters() },
        snapshot: current,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    expect(await screen.findByText("This credential can't read cron")).toBeTruthy()
    expect(requested.filter((url) => url.includes('/cron'))).toEqual([])
  })

  test.each(['stale', 'daemonSwitching', 'reconnecting', 'remote', 'expired', 'scoped'])(
    'fences project sync display when authority is %s',
    async (reason) => {
      setGeneratedFetch(syncedProjectFetch())
      const current = snapshot()
      const props = {
        route: {
          kind: 'kata' as const,
          projectUID: current.catalog[0]!.project.uid,
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: current,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      }
      const view = render(AppShell, { props })
      await screen.findByRole('button', { name: 'No changes to send' })
      const next = snapshot()
      if (reason === 'expired') next.capabilities.expires_at = '2020-01-01T00:00:00Z'
      if (reason === 'scoped')
        next.capabilities.scope = {
          kind: 'issue_subtree',
          project_uid: next.catalog[0]!.project.uid,
          root_issue_uid: next.collection[0]!.uid,
        }
      await view.rerender({
        ...props,
        snapshot: next,
        stale: reason === 'stale',
        daemonSwitching: reason === 'daemonSwitching',
        reconnecting: reason === 'reconnecting',
        activeDaemonID: reason === 'remote' ? 'other-hub' : undefined,
        daemons:
          reason === 'remote'
            ? [
                {
                  id: 'other-hub',
                  url: 'https://other.example',
                  default: true,
                  auth: 'token',
                  health: 'connected',
                  local: false,
                },
              ]
            : [],
      })
      expect(screen.queryByRole('button', { name: 'No changes to send' })).toBeNull()
    },
  )

  test('keeps a healthy connection hidden during refresh while preserving attention states', async () => {
    const props = {
      route: {
        kind: 'kata' as const,
        view: 'all-open' as const,
        graph: false,
        filters: { status: [], owner: [], label: [], relationship: [] },
      },
      snapshot: snapshot(),
      loading: false,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const onRetryConnection = vi.fn(async () => {})
    const view = render(AppShell, { props: { ...props, onRetryConnection } })
    expect(screen.queryByRole('status', { name: 'Active connection' })).toBeNull()
    await view.rerender({
      ...props,
      daemons: [{ id: 'example-local', url: '', default: true, auth: 'none', health: 'down' }],
      activeDaemonID: 'example-local',
    })
    expect(screen.queryByRole('status', { name: 'Active connection' })).toBeNull()
    await view.rerender({ ...props, loading: true, canMutate: false })
    expect(screen.queryByRole('status', { name: 'Active connection' })).toBeNull()
    expect(screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled')).toBe(
      'true',
    )

    for (const [state, label] of [
      ['stale', 'Connection unavailable'],
      ['stale-reconnecting', 'Reconnecting'],
      ['reconnecting', 'Reconnecting'],
      ['switching', 'Connecting'],
      ['authentication', 'Authentication required'],
      ['readonly', 'Read-only'],
    ] as const) {
      await view.rerender({
        ...props,
        loading: true,
        stale: state === 'stale' || state === 'stale-reconnecting',
        reconnecting: state === 'reconnecting' || state === 'stale-reconnecting',
        onRetryConnection,
        daemonSwitching: state === 'switching',
        daemonError: state === 'authentication' ? 'Authentication required' : undefined,
        readOnly: state === 'readonly',
      })
      const strip = screen.getByRole('status', { name: 'Active connection' })
      expect(strip.textContent).toContain(label)
      const retry = within(strip).queryByRole('button', { name: 'Retry' })
      expect(retry !== null).toBe(state === 'stale' || state === 'stale-reconnecting')
    }
    await view.rerender({ ...props, stale: true, onRetryConnection })
    await fireEvent.click(
      within(screen.getByRole('status', { name: 'Active connection' })).getByRole('button', {
        name: 'Retry',
      }),
    )
    expect(onRetryConnection).toHaveBeenCalledOnce()
  })

  test.each([
    ['static_token', 'Shared daemon token'],
    ['bootstrap', 'Bootstrap token'],
    ['insecure_readonly', 'Anonymous (read-only)'],
    ['unauthenticated_private_network', 'Unauthenticated private network'],
    ['trusted_proxy_absent', 'Proxy without account'],
    ['web_local', 'Local, no sign-in'],
    ['none', 'Local, no sign-in'],
  ])('labels an actorless %s connection as %s', (authKind, label) => {
    const current = snapshot()
    Object.assign(current.capabilities, { auth_kind: authKind })
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: current,
        loading: false,
        readOnly: true,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    const summary = screen.getByRole('status', { name: 'Active connection' })
    expect(summary.textContent).toContain(`Account: ${label}`)
  })

  test('says a hub that predates account reporting did not report one', () => {
    const current = snapshot()
    current.capabilities.writable = false
    delete current.capabilities.auth_kind
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: current,
        loading: false,
        ...mutationProps({ canMutate: false }),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    const summary = screen.getByRole('status', { name: 'Active connection' })
    expect(summary.textContent).toContain('Account: Not reported by hub')
    expect(summary.textContent).not.toContain('No account')
  })

  test('shows only the active hub account and clears identity while switching', async () => {
    const current = snapshot()
    Object.assign(current.capabilities, { account: 'member-one', token_audit_read: false })
    const props = {
      route: {
        kind: 'kata' as const,
        view: 'all-open' as const,
        graph: false,
        filters: { status: [], owner: [], label: [], relationship: [] },
      },
      snapshot: current,
      loading: false,
      readOnly: true,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
      daemons: [
        {
          id: 'hub-one',
          url: 'https://daemon.example',
          default: true,
          auth: 'token' as const,
          health: 'connected' as const,
        },
      ],
      activeDaemonID: 'hub-one',
    }
    const view = render(AppShell, { props })
    const summary = screen.getByRole('status', { name: 'Active connection' })
    expect(summary.textContent).toContain('hub-one')
    expect(summary.textContent).toContain('member-one')
    expect(summary.textContent).toContain('Read-only')
    await view.rerender({ ...props, daemonSwitching: true })
    expect(summary.textContent).toContain('Connecting')
    expect(summary.textContent).not.toContain('member-one')
    const next = snapshot()
    Object.assign(next.capabilities, { account: 'member-two', token_audit_read: false })
    await view.rerender({
      ...props,
      snapshot: next,
      activeDaemonID: 'hub-two',
      daemons: [{ ...props.daemons[0]!, id: 'hub-two' }],
      daemonSwitching: false,
    })
    expect(summary.textContent).toContain('hub-two')
    expect(summary.textContent).toContain('member-two')
    expect(summary.textContent).not.toContain('member-one')
    await view.rerender({ ...props, stale: true, reconnecting: true })
    expect(summary.textContent).toContain('Reconnecting')
    expect(summary.textContent).not.toContain('member-one')
  })

  test('active connection expires without requiring credential inventory', async () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-01-01T00:00:00Z'))
    const current = snapshot()
    Object.assign(current.capabilities, {
      account: 'expiring-member',
      expires_at: '2026-01-01T00:00:02Z',
      token_audit_read: false,
    })
    const props = {
      route: {
        kind: 'kata' as const,
        view: 'all-open' as const,
        graph: false,
        filters: { status: [], owner: [], label: [], relationship: [] },
      },
      snapshot: current,
      loading: false,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const view = render(AppShell, { props })
    expect(screen.queryByRole('status', { name: 'Active connection' })).toBeNull()
    await vi.advanceTimersByTimeAsync(3000)
    const summary = screen.getByRole('status', { name: 'Active connection' })
    expect(summary.textContent).toContain('Credential expired')
    await view.rerender({ ...props, stale: true, daemonError: 'Authentication required' })
    expect(summary.textContent).toContain('Authentication required')
    expect(summary.textContent).not.toContain('expiring-member')
  })

  test('connects the ported navigation, filters, and collection to canonical routes', async () => {
    const onNavigate = vi.fn<(route: AppRoute) => void>()
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: snapshot(),
        loading: false,
        ...mutationProps(),
        onNavigate,
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    expect(screen.getByRole('button', { name: /Example issue/ })).not.toBeNull()
    expect(
      within(screen.getByRole('region', { name: 'Kata navigation' })).getByRole('button', {
        name: /example-project/,
      }),
    ).not.toBeNull()

    await fireEvent.click(screen.getByRole('button', { name: 'Scheduled' }))
    expect(onNavigate).toHaveBeenCalledWith({
      kind: 'kata',
      view: 'scheduled',
      graph: false,
      filters: { status: [], owner: [], label: [], relationship: [] },
    })

    await fireEvent.input(screen.getByLabelText('Search tasks'), { target: { value: 'example' } })
    await waitFor(() =>
      expect(onNavigate).toHaveBeenCalledWith({
        kind: 'kata',
        view: 'all-open',
        graph: false,
        filters: { status: [], owner: [], label: [], relationship: [], text: 'example' },
      }),
    )

    await fireEvent.click(screen.getByRole('button', { name: 'Open reachable graph' }))
    expect(onNavigate).toHaveBeenCalledWith({
      kind: 'kata',
      view: 'all-open',
      issueUID: '01J00000000000000000000001',
      graph: true,
      filters: { status: [], owner: [], label: [], relationship: [] },
    })

    await fireEvent.click(screen.getByRole('button', { name: /Example issue/ }))
    expect(onNavigate).toHaveBeenCalledWith({
      kind: 'kata',
      view: 'all-open',
      issueUID: '01J00000000000000000000001',
      graph: false,
      filters: { status: [], owner: [], label: [], relationship: [] },
    })
  })

  test.each([
    ['Example issue', false],
    ['Open reachable graph', true],
  ])('keeps a pending search when opening %s', async (button, graph) => {
    const route = {
      kind: 'kata' as const,
      view: 'all-open' as const,
      graph: false,
      filters: { status: [], owner: [], label: [], relationship: [] },
    }
    const onNavigate = vi.fn<(route: AppRoute) => void>()
    const props = {
      route,
      snapshot: snapshot(),
      loading: false,
      ...mutationProps(),
      onNavigate,
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const { rerender } = render(AppShell, { props })
    await fireEvent.input(screen.getByLabelText('Search tasks'), { target: { value: 'example' } })
    await rerender({ ...props, requestedRoute: onNavigate.mock.lastCall![0] })
    await fireEvent.click(screen.getByRole('button', { name: new RegExp(button) }))
    expect(onNavigate).toHaveBeenLastCalledWith({
      ...route,
      issueUID: '01J00000000000000000000001',
      graph,
      filters: { ...route.filters, text: 'example' },
    })
  })

  test('opens a task while Settings is pending', async () => {
    const current = snapshot()
    current.capabilities.token_audit_read = true
    const route = {
      kind: 'kata' as const,
      view: 'all-open' as const,
      graph: false,
      filters: { status: [], owner: [], label: [], relationship: [] },
    }
    const onNavigate = vi.fn<(route: AppRoute) => void>()
    const props = {
      route,
      snapshot: current,
      loading: false,
      ...mutationProps(),
      onNavigate,
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const { rerender } = render(AppShell, { props })
    await fireEvent.click(screen.getByRole('button', { name: 'Settings' }))
    await rerender({ ...props, requestedRoute: onNavigate.mock.lastCall![0] })
    await fireEvent.click(screen.getByRole('button', { name: /Example issue/ }))
    expect(onNavigate).toHaveBeenLastCalledWith({
      ...route,
      issueUID: '01J00000000000000000000001',
    })
  })

  const project = '01J00000000000000000000002'
  const issue = '01J00000000000000000000001'
  const repeatedFilters = {
    status: ['open', 'ready'],
    owner: ['user-a', 'user-b'],
    label: ['backend', 'frontend'],
    relationship: ['blocks'],
  }
  test.each([
    ['same project', 'all-open', project, project, issue, true, repeatedFilters],
    ['different project', 'all-open', project, 'other-project', undefined, true, {}],
    ['implicit Inbox', undefined, undefined, undefined, issue, true, {}],
    ['accepted filters', 'all-open', undefined, undefined, undefined, false, repeatedFilters],
  ] as const)(
    'search preserves the %s',
    async (_name, view, projectUID, requestedProjectUID, issueUID, hasRequest, pending) => {
      const onNavigate = vi.fn<(route: AppRoute) => void>()
      const requestedView = view ?? 'inbox'
      const filters = {
        status: [],
        owner: [],
        label: [],
        relationship: [],
        ...pending,
      } as ShareableFilters
      const route = {
        kind: 'kata' as const,
        ...(view ? { view } : {}),
        ...(projectUID ? { projectUID } : {}),
        graph: false,
        filters: hasRequest ? { status: [], owner: [], label: [], relationship: [] } : filters,
      }
      render(AppShell, {
        props: {
          route,
          ...(hasRequest
            ? {
                requestedRoute: {
                  ...route,
                  view: requestedView,
                  ...(requestedProjectUID ? { projectUID: requestedProjectUID } : {}),
                  issueUID: issue,
                  filters,
                },
              }
            : {}),
          snapshot: snapshot(),
          loading: false,
          ...mutationProps(),
          onNavigate,
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })
      await fireEvent.input(screen.getByLabelText('Search tasks'), {
        target: { value: 'example' },
      })
      expect(onNavigate).toHaveBeenLastCalledWith(
        expect.objectContaining({ filters: { ...filters, text: 'example' } }),
      )
      expect(onNavigate.mock.lastCall?.[0].projectUID).toBe(projectUID)
      expect(onNavigate.mock.lastCall?.[0].issueUID).toBe(issueUID)
      expect(onNavigate.mock.lastCall?.[0].view).toBe(requestedView)
    },
  )

  test('keeps the requested query when an older snapshot arrives', async () => {
    const route = {
      kind: 'kata' as const,
      view: 'all-open' as const,
      graph: false,
      filters: { status: [], owner: [], label: [], relationship: [] },
    }
    const props = {
      route,
      snapshot: snapshot(),
      loading: false,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const { rerender } = render(AppShell, { props })
    const input = screen.getByLabelText<HTMLInputElement>('Search tasks')
    await fireEvent.input(input, { target: { value: 'second ' } })
    await fireEvent.input(input, { target: { value: 'second t' } })
    await rerender({
      ...props,
      route: { ...route, filters: { ...route.filters, text: 'second' } },
      requestedRoute: { ...route, filters: { ...route.filters, text: 'second t' } },
    })
    expect(input.value).toBe('second t')
  })

  test('stays in the landing Inbox while selecting, graphing, and narrowing', async () => {
    const onNavigate = vi.fn<(route: AppRoute) => void>()
    const landing = {
      kind: 'kata' as const,
      graph: false,
      filters: { status: [], owner: [], label: [], relationship: [] },
    }
    render(AppShell, {
      props: {
        route: landing,
        snapshot: snapshot(),
        loading: false,
        ...mutationProps(),
        onNavigate,
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: /Example issue/ }))
    expect(onNavigate).toHaveBeenLastCalledWith({
      ...landing,
      view: 'inbox',
      issueUID: '01J00000000000000000000001',
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Open reachable graph' }))
    expect(onNavigate).toHaveBeenLastCalledWith({
      ...landing,
      view: 'inbox',
      issueUID: '01J00000000000000000000001',
      graph: true,
    })

    await fireEvent.click(screen.getByRole('button', { name: /^Filter$/ }))
    await fireEvent.click(screen.getByRole('button', { name: /Project: All projects/i }))
    await fireEvent.mouseDown(screen.getByRole('option', { name: /example-project/ }))
    await waitFor(() =>
      expect(onNavigate).toHaveBeenLastCalledWith({
        ...landing,
        view: 'inbox',
        projectUID: '01J00000000000000000000002',
      }),
    )
  })

  test('identity bootstrap administers access', async () => {
    setGeneratedFetch(async (input) =>
      isTeamsList(input) ? Response.json({ teams: [] }) : policyResponse('all', [], 1),
    )
    const onAccessMutation = vi.fn(executeAccessMutation)
    const props = accessProps(onAccessMutation)
    Object.assign(props.snapshot.capabilities, { access_admin: true, writable: false })
    render(AppShell, { props: { ...props, canMutate: false, readOnly: true } })
    expect(screen.getByRole('heading', { name: 'Teams' })).not.toBeNull()
    await waitFor(() =>
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'New team' }).disabled).toBe(
        false,
      ),
    )
    await fireEvent.click(screen.getByRole('button', { name: 'New team' }))
    expect(screen.getByLabelText<HTMLInputElement>('New team name').disabled).toBe(false)
  })

  test('keeps a new token visible when switching settings tabs', async () => {
    setGeneratedFetch(async (input) => {
      if (requestURL(input).endsWith('/api/v1/tokens'))
        return Response.json({ plaintext: 'example-secret' })
      return isTeamsList(input) ? Response.json({ teams: [] }) : policyResponse('all', [], 1)
    })
    const props = accessProps(executeAccessMutation)
    const onIssued = vi.fn()
    const view = render(AppShell, { props: { ...props, onIssued } })
    await fireEvent.click(screen.getByRole('button', { name: 'New token' }))
    await fireEvent.input(screen.getByLabelText('Account'), { target: { value: 'example-bot' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Create' }))
    await waitFor(() => expect(onIssued).toHaveBeenCalled())
    await view.rerender({ issuedToken: 'example-secret' })
    expect(await screen.findByText('example-secret')).not.toBeNull()
    await view.rerender({ route: settingsRoute('appearance') })
    await view.rerender({ route: settingsRoute('access') })
    expect(screen.getByText('example-secret')).not.toBeNull()
  })

  test('shows Teams and Project visibility as separate sections for an access administrator', () => {
    setGeneratedFetch(async (input) =>
      isTeamsList(input) ? Response.json({ teams: [] }) : policyResponse('all', [], 1),
    )
    const authorized = snapshot()
    authorized.capabilities.token_audit_read = true
    authorized.capabilities.access_admin = true
    render(AppShell, {
      props: {
        route: settingsRoute('access'),
        snapshot: authorized,
        loading: false,
        ...mutationProps(),
        onAccessMutation: executeAccessMutation,
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    expect(screen.getByRole('heading', { name: 'Teams' })).not.toBeNull()
    expect(screen.getByRole('heading', { name: 'Project visibility' })).not.toBeNull()
    expect(screen.getByRole('button', { name: 'Access' })).not.toBeNull()
  })

  test('creates a team through the existing mutation authority and refreshes the list', async () => {
    const calls: { url: string; init: RequestInit | undefined }[] = []
    let created = false
    setGeneratedFetch(async (input, init) => {
      calls.push({ url: requestURL(input), init })
      if (!isTeamsList(input)) return policyResponse('all', [], 1)
      if (init?.method === 'POST') {
        created = true
        return Response.json({ team: { uid: 'team-one', name: 'Example team', revision: 1 } })
      }
      return Response.json({
        teams: created ? [{ uid: 'team-one', name: 'Example team', revision: 1 }] : [],
      })
    })
    const onAccessMutation = vi.fn(
      async (_draft: unknown, mutate: (context: MutationContext) => Promise<MutationResult>) => {
        const result = await mutate({
          headers: new Headers({ 'X-Test-Authority': 'current' }),
          body: (body) => body,
        })
        return result.status === 200
      },
    )
    render(AppShell, { props: accessProps(onAccessMutation) })
    await waitFor(() =>
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'New team' }).disabled).toBe(
        false,
      ),
    )
    await createTeamNamed('Example team')
    await waitFor(() => expect(teamRow('Example team')).not.toBeNull())
    expect(onAccessMutation).toHaveBeenCalledOnce()
    const write = calls.find((call) => call.init?.method === 'POST')!
    expect(new URL(write.url).pathname).toBe('/api/v1/teams')
    expect(requestJSON(write.init?.body)).toEqual({ name: 'Example team' })
    expect(new Headers(write.init?.headers).get('X-Test-Authority')).toBe('current')
    expect(
      calls.filter((call) => isTeamsList(call.url) && call.init?.method === 'GET').length,
    ).toBeGreaterThanOrEqual(2)
  })

  test.each([false, true])('recovers a teams read failure, exhausted: %s', async (exhausted) => {
    vi.useFakeTimers()
    let reads = 0
    setGeneratedFetch(async (input) => {
      if (!isTeamsList(input)) return policyResponse('all', [], 1)
      reads++
      return reads <= (exhausted ? 4 : 1)
        ? new Response('', { status: 503 })
        : Response.json({ teams: [{ uid: 'team-one', name: 'Example team', revision: 1 }] })
    })
    render(AppShell, { props: accessProps(executeAccessMutation) })
    await vi.advanceTimersByTimeAsync(0)
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Refresh teams' }).disabled).toBe(
      true,
    )
    await vi.advanceTimersByTimeAsync(exhausted ? 7000 : 1000)
    if (exhausted) {
      expect(screen.getByText("Couldn't load teams. Refresh to try again.")).not.toBeNull()
      await fireEvent.click(screen.getByRole('button', { name: 'Refresh teams' }))
      await vi.advanceTimersByTimeAsync(0)
    }
    expect(teamRow('Example team')).not.toBeNull()
    expect(screen.queryByText("Couldn't load teams. Refresh to try again.")).toBeNull()
    expect(reads).toBe(exhausted ? 5 : 2)
  })

  test('manages selected team membership and deletion through owner mutation authority', async () => {
    const writes: { path: string; method: string }[] = []
    let members = ['existing-member']
    let deleted = false
    setGeneratedFetch(async (input, init) => {
      const path = new URL(requestURL(input)).pathname
      if (path === '/api/v1/projects/7/access') return policyResponse('all', [], 1)
      if (init?.method !== 'GET') {
        writes.push({ path, method: init!.method! })
        if (path.endsWith('/members/new-member')) members = [...members, 'new-member']
        else if (path.endsWith('/members/existing-member'))
          members = members.filter((member) => member !== 'existing-member')
        else deleted = true
        return Response.json({ changed: true })
      }
      return Response.json(
        path === '/api/v1/teams'
          ? { teams: deleted ? [] : [{ uid: 'team-one', name: 'Example team', revision: 1 }] }
          : { team: { uid: 'team-one', name: 'Example team', revision: 1 }, members },
      )
    })
    render(AppShell, { props: accessProps(executeAccessMutation) })
    await openTeam('Example team')
    await screen.findByText('existing-member')
    await fireEvent.click(screen.getByRole('button', { name: 'Add member' }))
    const account = screen.getByLabelText<HTMLInputElement>('Member account')
    await fireEvent.input(account, { target: { value: 'new-member' } })
    await fireEvent.submit(account.form!)
    await screen.findByText('new-member')
    await fireEvent.click(screen.getByRole('button', { name: 'Remove existing-member' }))
    await waitFor(() => expect(screen.queryByText('existing-member')).toBeNull())
    await fireEvent.click(screen.getByRole('button', { name: 'Delete Example team' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Delete team' }))
    await waitFor(() => expect(teamRow('Example team')).toBeNull())
    expect(writes).toEqual([
      { path: '/api/v1/teams/team-one/members/new-member', method: 'PUT' },
      { path: '/api/v1/teams/team-one/members/existing-member', method: 'DELETE' },
      { path: '/api/v1/teams/team-one', method: 'DELETE' },
    ])
  })

  test('disables team actions during refresh and removes a deleted team', async () => {
    vi.useFakeTimers()
    let deletes = 0
    let refreshFailed = false
    setGeneratedFetch(async (input, init) => {
      const path = new URL(requestURL(input)).pathname
      if (path === '/api/v1/projects/7/access') return policyResponse('all', [], 1)
      if (init?.method === 'DELETE') {
        deletes++
        return Response.json({ changed: true })
      }
      if (path === '/api/v1/teams') {
        if (deletes || refreshFailed) return new Response('', { status: 503 })
        return Response.json({ teams: [{ uid: 'team-one', name: 'Example team', revision: 1 }] })
      }
      return Response.json({
        team: { uid: 'team-one', name: 'Example team', revision: 1 },
        members: ['user-a'],
      })
    })
    render(AppShell, { props: accessProps(executeAccessMutation) })
    await vi.advanceTimersByTimeAsync(0)
    await fireEvent.click(teamRow('Example team')!)
    await vi.advanceTimersByTimeAsync(0)
    refreshFailed = true
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh teams' }))
    await vi.advanceTimersByTimeAsync(0)
    expect(
      screen.getByRole<HTMLButtonElement>('button', { name: 'Delete Example team' }).disabled,
    ).toBe(true)
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Remove user-a' }).disabled).toBe(
      true,
    )
    refreshFailed = false
    await vi.advanceTimersByTimeAsync(1000)
    await fireEvent.click(screen.getByRole('button', { name: 'Delete Example team' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Delete team' }))
    await vi.advanceTimersByTimeAsync(0)
    expect(deletes).toBe(1)
    expect(screen.queryByRole('button', { name: 'Delete Example team' })).toBeNull()
    await vi.advanceTimersByTimeAsync(7000)
    expect(teamRow('Example team')).toBeNull()
  })

  test('reloads the selected project policy after deleting one of its teams', async () => {
    const writes: unknown[] = []
    let deleted = false
    let policyReads = 0
    setGeneratedFetch(async (input, init) => {
      const path = new URL(requestURL(input)).pathname
      if (init?.method === 'DELETE' && path === '/api/v1/teams/team-one') {
        deleted = true
        return Response.json({ changed: true })
      }
      if (init?.method === 'PUT') {
        writes.push(requestJSON(init.body))
        return Response.json({ changed: true })
      }
      if (path === '/api/v1/teams')
        return Response.json({
          teams: deleted ? [] : [{ uid: 'team-one', name: 'Example team', revision: 1 }],
        })
      if (path === '/api/v1/teams/team-one')
        return Response.json({
          team: { uid: 'team-one', name: 'Example team', revision: 1 },
          members: [],
        })
      if (path === '/api/v1/projects/7/access') {
        policyReads++
        return deleted ? policyResponse('teams', [], 5) : policyResponse('teams', ['team-one'], 4)
      }
      throw new Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`)
    })
    render(AppShell, { props: accessProps(executeAccessMutation) })
    await openTeam('Example team')
    await waitFor(() => expect(visibilitySelect().disabled).toBe(false))

    await fireEvent.click(screen.getByRole('button', { name: 'Delete Example team' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Delete team' }))
    await waitFor(() => expect(teamRow('Example team')).toBeNull())
    // Deleting the last team keeps the project restricted to teams; only the
    // policy revision moves, so the refreshed form must not widen visibility.
    await waitFor(() => expect(policyReads).toBe(2))
    await waitFor(() => expect(visibilitySelect().disabled).toBe(false))
    expect(visibilitySelect().textContent).toContain('Selected teams')
    expect(writes).toEqual([])
  })

  test('does not refresh an old team scene after authority changes during a write', async () => {
    let reads = 0
    setGeneratedFetch(async (input) => {
      if (!isTeamsList(input)) return policyResponse('all', [], 1)
      reads++
      return Response.json({ teams: [] })
    })
    let finish!: (value: boolean) => void
    const onAccessMutation = vi.fn(
      () =>
        new Promise<boolean>((resolve) => {
          finish = resolve
        }),
    )
    const props = accessProps(onAccessMutation)
    const view = render(AppShell, { props })
    await waitFor(() =>
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'New team' }).disabled).toBe(
        false,
      ),
    )
    await createTeamNamed('Example team')
    await waitFor(() => expect(onAccessMutation).toHaveBeenCalledOnce())
    await view.rerender({ ...props, daemonSwitching: true })
    finish(true)
    await new Promise((resolve) => setTimeout(resolve, 20))
    expect(reads).toBe(1)
    expect(screen.queryByLabelText('New team name')).toBeNull()
  })

  test.each(['visibility', 'team name', 'member name'])(
    'keeps the %s draft when switching Settings sections',
    async (draft) => {
      setGeneratedFetch(async (input) => {
        const path = new URL(requestURL(input)).pathname
        if (path === '/api/v1/teams')
          return Response.json({ teams: [{ uid: 'team-one', name: 'Example team', revision: 1 }] })
        if (path === '/api/v1/teams/team-one') return Response.json({ members: [] })
        return policyResponse('all', [], 4)
      })
      const props = accessProps(executeAccessMutation)
      const view = render(AppShell, { props })
      await screen.findByText('Example team')
      await waitFor(() => expect(visibilitySelect().disabled).toBe(false))
      if (draft === 'visibility') {
        await chooseVisibility('Selected teams')
      } else if (draft === 'team name') {
        await fireEvent.click(screen.getByRole('button', { name: 'New team' }))
        await fireEvent.input(screen.getByLabelText('New team name'), {
          target: { value: 'Draft team' },
        })
      } else {
        await openTeam('Example team')
        await fireEvent.click(await screen.findByRole('button', { name: 'Add member' }))
        await fireEvent.input(screen.getByLabelText('Member account'), {
          target: { value: 'draft-member' },
        })
      }
      await view.rerender({ ...props, route: settingsRoute('appearance') })
      expect(screen.getByRole('heading', { name: 'General' })).not.toBeNull()
      await view.rerender({ ...props, route: settingsRoute('access') })
      if (draft === 'visibility') {
        expect(visibilitySelect().textContent).toContain('Selected teams')
        expect(screen.getByText('Pick a team to save.')).not.toBeNull()
      } else {
        const label = draft === 'team name' ? 'New team name' : 'Member account'
        expect(screen.getByLabelText<HTMLInputElement>(label).value).toBe(
          draft === 'team name' ? 'Draft team' : 'draft-member',
        )
      }
    },
  )

  test('discards late member and policy reads after switching selections', async () => {
    let finishMembers!: (response: Response) => void
    let finishPolicy!: (response: Response) => void
    const writes: unknown[] = []
    setGeneratedFetch(async (input, init) => {
      const path = new URL(requestURL(input)).pathname
      if (path === '/api/v1/teams/team-one')
        return new Promise<Response>((resolve) => {
          finishMembers = resolve
        })
      if (path === '/api/v1/projects/7/access' && init?.method !== 'PUT')
        return new Promise<Response>((resolve) => {
          finishPolicy = resolve
        })
      if (path === '/api/v1/teams/team-two') return Response.json({ members: ['second-member'] })
      if (path === '/api/v1/projects/8/access' && init?.method === 'PUT') {
        writes.push(requestJSON(init?.body))
        return policyResponse('teams', ['team-one'], 6)
      }
      if (path === '/api/v1/projects/8/access') return policyResponse('all', [], 5)
      return Response.json({
        teams: [
          { uid: 'team-one', name: 'Example team', revision: 1 },
          { uid: 'team-two', name: 'Second team', revision: 1 },
        ],
      })
    })
    const props = accessProps(executeAccessMutation)
    const first = props.snapshot.catalog[0]!
    props.snapshot.catalog = [
      first,
      {
        ...first,
        project: {
          ...first.project,
          id: 8,
          uid: '01J00000000000000000000003',
          name: 'second-project',
        },
      },
    ]
    render(AppShell, { props })
    await openTeam('Example team')
    await waitFor(() => {
      expect(finishMembers).toBeTypeOf('function')
      expect(finishPolicy).toBeTypeOf('function')
    })
    await openTeam('Second team')
    await fireEvent.click(screen.getByRole('combobox', { name: /^Project:/ }))
    await fireEvent.click(screen.getByRole('option', { name: 'second-project' }))
    await within(teamDetails('Second team')).findByText('second-member')
    await waitFor(() => expect(visibilitySelect().disabled).toBe(false))
    finishMembers(Response.json({ members: ['late-private-member'] }))
    finishPolicy(
      Response.json({
        policy: {
          project_uid: 'old-project',
          visibility: 'teams',
          team_uids: ['late-private-team'],
          revision: 8,
        },
      }),
    )
    await new Promise((resolve) => setTimeout(resolve, 20))
    expect(screen.queryByText('late-private-member')).toBeNull()
    expect(within(teamDetails('Second team')).getByText('second-member')).toBeTruthy()
    expect(visibilitySelect().textContent).toContain('Everyone')
    await chooseVisibility('Selected teams')
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Example team' }))
    await waitFor(() => expect(writes).toHaveLength(1))
    expect(writes[0]).toEqual({ visibility: 'teams', team_uids: ['team-one'], revision: 5 })
  })

  test('preserves access selections with disabled controls during a same-authority snapshot refresh', async () => {
    setGeneratedFetch(async (input) => {
      const path = new URL(requestURL(input)).pathname
      if (path === '/api/v1/projects/7/access') return policyResponse('all', [], 1)
      return Response.json(
        path === '/api/v1/teams'
          ? { teams: [{ uid: 'team-one', name: 'Example team', revision: 1 }] }
          : { members: ['existing-member'] },
      )
    })
    const props = accessProps(executeAccessMutation)
    const view = render(AppShell, { props })
    await openTeam('Example team')
    await screen.findByText('existing-member')
    await fireEvent.click(screen.getByRole('button', { name: 'Add member' }))
    const account = () => screen.getByLabelText<HTMLInputElement>('Member account')
    await fireEvent.input(account(), { target: { value: 'new-member' } })
    expect(account().disabled).toBe(false)
    await view.rerender({ ...props, loading: true, canMutate: false })
    expect(screen.getByText('existing-member')).not.toBeNull()
    expect(account().value).toBe('new-member')
    expect(account().disabled).toBe(true)
    await view.rerender({ ...props, loading: false, canMutate: true })
    expect(screen.getByText('existing-member')).not.toBeNull()
    expect(account().value).toBe('new-member')
    expect(account().disabled).toBe(false)
    await view.rerender({ ...props, loading: false, canMutate: false, stale: true })
    expect(screen.queryByRole('heading', { name: 'Teams' })).toBeNull()
  })

  test.each([
    'admin',
    'nonadmin',
    'readonly',
    'stale',
    'expired',
    'switching',
    'remote',
    'reconnecting',
  ])('withholds access management from %s authority', (kind) => {
    const current = snapshot()
    current.capabilities.token_audit_read = kind !== 'nonadmin'
    current.capabilities.access_admin = kind !== 'nonadmin' && kind !== 'readonly'
    if (kind === 'readonly') current.capabilities.writable = false
    if (kind === 'expired') current.capabilities.expires_at = '2000-01-01T00:00:00Z'
    render(AppShell, {
      props: {
        route: settingsRoute('access'),
        snapshot: current,
        loading: false,
        ...mutationProps(),
        stale: kind === 'stale',
        daemonSwitching: kind === 'switching',
        reconnecting: kind === 'reconnecting',
        activeDaemonID: kind === 'remote' ? 'remote-hub' : undefined,
        onAccessMutation: executeAccessMutation,
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    const allowed = kind === 'admin'
    expect(screen.queryByRole('heading', { name: 'Teams' }) !== null).toBe(allowed)
    expect(screen.queryByRole('button', { name: 'New token' }) !== null).toBe(allowed)
    if (kind === 'nonadmin') expect(screen.queryByRole('button', { name: 'Access' })).toBeNull()
    else expect(screen.getByRole('group', { name: 'Credential filters' })).toBeTruthy()
  })

  test('lists Credentials in Settings only with the advertised capability', async () => {
    const onNavigate = vi.fn<(route: AppRoute) => void>()
    const authorized = snapshot()
    authorized.capabilities.token_audit_read = true
    authorized.capabilities.access_admin = true
    const view = render(AppShell, {
      props: {
        route: settingsRoute('appearance'),
        snapshot: authorized,
        loading: false,
        ...mutationProps(),
        onNavigate,
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Access' }))
    expect(onNavigate).toHaveBeenCalledWith({
      kind: 'kata',
      view: 'settings',
      section: 'access',
      graph: false,
      filters: { status: [], owner: [], label: [], relationship: [] },
    })

    const unauthorized = snapshot()
    await view.rerender({ snapshot: unauthorized })
    expect(screen.queryByRole('button', { name: 'Access' })).toBeNull()
  })

  test('keeps the accepted Settings section when access becomes unavailable', async () => {
    const authorized = snapshot()
    authorized.capabilities.access_admin = true
    const props = {
      route: settingsRoute('appearance'),
      snapshot: authorized,
      loading: false,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const view = render(AppShell, { props })
    await fireEvent.click(screen.getByRole('button', { name: 'Access' }))
    expect(screen.getByRole('button', { name: 'General' }).getAttribute('aria-current')).toBe(
      'true',
    )
    await view.rerender({ ...props, stale: true })
    expect(screen.getByRole('button', { name: 'General' }).getAttribute('aria-current')).toBe(
      'true',
    )
    expect(screen.getByRole('heading', { name: 'General' })).not.toBeNull()
  })

  test('renders Credentials as a Settings section with the Settings tab selected', () => {
    const authorized = snapshot()
    authorized.capabilities.token_audit_read = true
    authorized.capabilities.access_admin = true
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'settings',
          section: 'access',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: authorized,
        loading: false,
        credentialTokens: [
          {
            id: 12,
            name: 'Worker',
            actor: 'agent-a',
            state: 'live',
            access: 'write',
            created_at: '2026-09-15T09:00:00Z',
            last_used_at: null,
            revoked_at: null,
          },
        ],
        onRefreshCredentials: vi.fn(),
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    expect(screen.getByRole('heading', { name: 'Tokens' })).not.toBeNull()
    expect(screen.getByText('Worker')).not.toBeNull()
    expect(screen.queryByLabelText('Search tasks')).toBeNull()
    expect(screen.getByRole('button', { name: 'Access' }).getAttribute('aria-current')).toBe('true')
    expect(screen.getByRole('button', { name: 'Settings' }).classList).toContain('active')
    expect(screen.getByRole('button', { name: 'All open' }).classList).not.toContain('active')
    expect(screen.queryByRole('button', { name: 'Back to issues' })).toBeNull()
  })

  test('opens Settings from the gear for a viewer without access administration', async () => {
    const onNavigate = vi.fn<(route: AppRoute) => void>()
    const member = snapshot()
    member.capabilities.writable = false
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: member,
        loading: false,
        readOnly: true,
        ...mutationProps({ canMutate: false }),
        onNavigate,
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Settings' }))
    expect(onNavigate).toHaveBeenCalledWith({
      kind: 'kata',
      view: 'settings',
      graph: false,
      filters: { status: [], owner: [], label: [], relationship: [] },
    })
  })

  test('renders Settings as a daemon screen for the remote host', async () => {
    setGeneratedFetch(
      vi.fn(async () =>
        Response.json({
          provider: 'none',
          download_bytes: 290_000_000,
          ollama_available: false,
          rebuild: false,
          can_change: false,
        }),
      ),
    )
    render(AppShell, {
      props: {
        route: settingsRoute(),
        snapshot: snapshot(),
        loading: false,
        daemons: [
          {
            id: 'local',
            url: 'http://127.0.0.1:7777',
            default: true,
            local: true,
            auth: 'none',
            health: 'connected',
          },
          {
            id: 'team',
            url: 'https://kata.example.com',
            default: false,
            auth: 'token',
            health: 'connected',
          },
        ],
        activeDaemonID: 'team',
        canAdministerDaemon: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    expect(screen.getByRole('heading', { name: 'Settings' })).not.toBeNull()
    expect(await screen.findByText(/kata\.example\.com/)).not.toBeNull()
    expect(screen.getByRole('heading', { name: 'Search by meaning' })).not.toBeNull()
    expect(
      screen.getByRole('button', { name: 'Search by meaning' }).getAttribute('aria-current'),
    ).toBe('true')
    expect(screen.queryByRole('button', { name: /layout/ })).toBeNull()
  })

  function renderReadOnlySearchSettings(status: Record<string, unknown>) {
    setGeneratedFetch(
      vi.fn(async () => Response.json({ download_bytes: 0, ollama_available: false, ...status })),
    )
    const readOnly = snapshot()
    readOnly.capabilities.writable = false
    render(AppShell, {
      props: {
        route: settingsRoute(),
        snapshot: readOnly,
        loading: false,
        canAdministerDaemon: true,
        ...mutationProps({ canMutate: false }),
        readOnly: true,
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
  }

  test('hides Turn off from a read-only credential on the local daemon', async () => {
    renderReadOnlySearchSettings({ provider: 'built_in', can_change: false, can_turn_off: true })
    expect(await screen.findByText('On', { exact: true })).not.toBeNull()
    expect(screen.queryByRole('button', { name: 'Turn off' })).toBeNull()
  })

  test('keeps Turn on for a read-only session the daemon lets administer search', async () => {
    renderReadOnlySearchSettings({ provider: 'none', can_change: true })
    expect(await screen.findByText('Off', { exact: true })).not.toBeNull()
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Turn on' }).disabled).toBe(false)
  })

  test.each([
    {
      name: 'a local daemon in the roster',
      location: 'https://proxy.example/settings',
      origin: 'http://127.0.0.1:7777',
      daemons: [
        {
          id: 'local',
          url: 'http://127.0.0.1:7777',
          default: true,
          local: true,
          auth: 'none' as const,
          health: 'connected' as const,
        },
      ],
      activeDaemonID: 'local',
      expected: /Downloads 290 MB once, shared/,
    },
    {
      name: 'a reserved origin without a routable address',
      location: 'https://app.invalid/settings',
      origin: 'https://app.invalid',
      daemons: [],
      activeDaemonID: undefined,
      expected: /Downloads 290 MB once, shared/,
    },
    {
      name: 'no selected daemon',
      location: 'https://proxy.example/settings',
      origin: 'http://127.0.0.1:7777',
      daemons: [],
      activeDaemonID: undefined,
      expected: /Downloads 290 MB once, shared/,
    },
    {
      name: 'a direct remote server',
      location: 'https://daemon.example/settings',
      origin: 'https://daemon.example',
      daemons: [],
      activeDaemonID: undefined,
      expected: 'Downloads 290 MB once to daemon.example',
    },
  ])(
    'formats download guidance for $name',
    async ({ location, origin, daemons, activeDaemonID, expected }) => {
      vi.stubGlobal('location', new URL(location))
      const current = snapshot()
      current.origin = origin
      setGeneratedFetch(async () =>
        Response.json({
          provider: 'none',
          download_bytes: 290_000_000,
          ollama_available: false,
          rebuild: false,
          can_change: true,
        }),
      )
      render(AppShell, {
        props: {
          route: settingsRoute(),
          snapshot: current,
          loading: false,
          daemons,
          activeDaemonID,
          canAdministerDaemon: true,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      expect(await screen.findByText(expected)).not.toBeNull()
      if (location.includes('proxy')) expect(screen.queryByText(/proxy\.example/)).toBeNull()
    },
  )

  describe('Settings', () => {
    function renderSettings(
      route: ReturnType<typeof settingsRoute> | ReturnType<typeof credentialsRoute>,
      capabilities: Partial<UISnapshot['capabilities']> = {},
    ) {
      setGeneratedFetch(async () => new Response('', { status: 503 }))
      const current = snapshot()
      Object.assign(current.capabilities, capabilities)
      const onNavigate = vi.fn<(route: AppRoute) => void>()
      render(AppShell, {
        props: {
          route,
          snapshot: current,
          loading: false,
          ...mutationProps(),
          onNavigate,
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })
      return { onNavigate }
    }

    test.each([
      ['credentials', credentialsRoute()],
      ['access', settingsRoute('access')],
    ])('opens the General address for unavailable %s', async (_label, route) => {
      const { onNavigate } = renderSettings(route, {
        token_audit_read: false,
        access_admin: false,
      })
      expect(screen.getByRole('heading', { name: 'General' })).not.toBeNull()
      await fireEvent.click(screen.getByRole('button', { name: 'General' }))

      expect(onNavigate).toHaveBeenCalledWith(settingsRoute('appearance'))
    })
  })

  test('keeps local daemon settings drafts until the daemon or sign-in changes', async () => {
    setGeneratedFetch(async () => new Response('', { status: 503 }))
    const current = snapshot()
    current.capabilities.daemon_settings = true
    const postFetch = vi.fn<typeof fetch>(async () =>
      Response.json({
        timezone: '',
        backup: { dir: '/srv/kata-backups', interval: '24h', retain: '5' },
        backup_locked: false,
      }),
    )
    const props = {
      route: settingsRoute('backups'),
      snapshot: current,
      loading: false,
      ...mutationProps(),
      searchSettingsPostFetch: postFetch,
      daemonSettingsSelected: true,
      canAdministerDaemon: true,
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const view = render(AppShell, { props })
    const folder = await screen.findByLabelText('Folder')
    await fireEvent.input(folder, { target: { value: '/srv/kata-copies' } })

    await view.rerender({ ...props, canAdministerDaemon: false, stale: true, reconnecting: true })
    expect(screen.getByLabelText('Folder')).toHaveProperty('value', '/srv/kata-copies')

    await view.rerender(props)
    expect(screen.getByLabelText('Folder')).toHaveProperty('value', '/srv/kata-copies')

    await view.rerender({ ...props, draftFenceGeneration: 1 })
    await waitFor(() =>
      expect(screen.getByLabelText('Folder')).toHaveProperty('value', '/srv/kata-backups'),
    )

    await view.rerender({ ...props, draftFenceGeneration: 1, daemonSettingsSelected: false })
    expect(screen.queryByLabelText('Folder')).toBeNull()
    expect(screen.queryByRole('button', { name: 'Backups' })).toBeNull()
  })

  test('shows task creation errors on Settings', () => {
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'settings',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: snapshot(),
        loading: false,
        ...mutationProps({ mutationMessage: 'validation: Action refused' }),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    expect(screen.getByRole('alert').textContent).toContain('validation: Action refused')
  })

  test('drops held keyboard selection when sidebar navigation begins', async () => {
    vi.useFakeTimers()
    const onNavigate = vi.fn<(route: AppRoute) => void>()
    const authority = snapshot()
    authority.collection.push({
      ...authority.collection[0]!,
      id: 2,
      uid: '01J00000000000000000000003',
      short_id: 'b2',
      qualified_id: 'example-project#b2',
      title: 'Second issue',
    })
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: authority,
        loading: false,
        ...mutationProps(),
        onNavigate,
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    const issue = screen.getByRole('button', { name: /Example issue/ })
    issue.focus()
    await fireEvent.keyDown(issue, { key: 'j', code: 'KeyJ' })
    await fireEvent.click(screen.getByRole('button', { name: 'Scheduled' }))
    await fireEvent.keyUp(window, { key: 'j', code: 'KeyJ' })
    await vi.advanceTimersByTimeAsync(100)

    expect(onNavigate).toHaveBeenCalledTimes(1)
    expect(onNavigate).toHaveBeenCalledWith({
      kind: 'kata',
      view: 'scheduled',
      graph: false,
      filters: { status: [], owner: [], label: [], relationship: [] },
    })
  })

  test('projects the selected project immediately from complete collection authority', () => {
    const complete = snapshot()
    complete.catalog.push({
      project: {
        active: true,
        id: 8,
        uid: '01J00000000000000000000003',
        name: 'other-project',
        metadata: { area: 'Work' },
        revision: 1,
        created_at: '2026-08-01T09:00:00.000Z',
      },
      stats: { Open: 1, Closed: 0, LastEventAt: '2026-08-01T12:00:00.000Z' },
    })
    complete.collection.push({
      id: 2,
      uid: '01J00000000000000000000004',
      project_id: 8,
      project_uid: '01J00000000000000000000003',
      project_name: 'other-project',
      short_id: 'b2',
      qualified_id: 'other-project#b2',
      title: 'Other issue',
      body: '',
      status: 'open',
      metadata: {},
      revision: 1,
      content_revision: 0,
      author: 'user-a',
      labels: [],
      created_at: '2026-08-01T09:00:00.000Z',
      updated_at: '2026-08-01T12:00:00.000Z',
    })

    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          projectUID: '01J00000000000000000000002',
          view: 'inbox',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: complete,
        loading: true,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    expect(screen.getByRole('button', { name: /Example issue/ })).not.toBeNull()
    expect(screen.queryByRole('button', { name: /Other issue/ })).toBeNull()
  })

  test('hides the Project filter in a dedicated project list', async () => {
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          projectUID: '01J00000000000000000000002',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: snapshot(),
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Filter' }))
    expect(screen.queryByRole('button', { name: /^Project:/ })).toBeNull()
  })

  test('resets grown rows when repeated label filters change', async () => {
    const current = snapshot()
    current.collection = Array.from({ length: 400 }, (_, index) => ({
      ...current.collection[0]!,
      id: index + 1,
      uid: `bulk-${index}`,
      short_id: `b${index}`,
      title: `Bulk ${index}`,
      labels: ['a', 'b', 'c', 'd'],
    }))
    const props = {
      route: {
        kind: 'kata' as const,
        view: 'all-open' as const,
        graph: false,
        filters: { status: [], owner: [], label: ['a', 'b'], relationship: [] },
      },
      snapshot: current,
      loading: false,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const { container, rerender } = render(AppShell, { props })
    expect(container.querySelectorAll('button.row')).toHaveLength(75)
    await fireEvent.keyDown(container.querySelector('button.row')!, { key: 'End' })
    expect(container.querySelectorAll('button.row')).toHaveLength(400)
    await rerender({
      ...props,
      route: { ...props.route, filters: { ...props.route.filters, label: ['a', 'd'] } },
    })
    expect(container.querySelectorAll('button.row')).toHaveLength(75)
  })

  test('shows and opens a closed linked task that the Open filter omits', async () => {
    setGeneratedFetch(projectSyncFetch())
    const selected = snapshot()
    const parent = selected.collection[0]!
    selected.selected = {
      state: 'available',
      issue: parent,
      comments: [],
      labels: [],
      links: [
        {
          id: 1,
          type: 'parent',
          from_issue_id: 2,
          from_issue_uid: '01J00000000000000000000009',
          from_qualified_id: 'example-project#c9',
          from_status: 'closed',
          from_title: 'Closed child task',
          to_issue_id: parent.id,
          to_issue_uid: parent.uid,
          to_qualified_id: parent.qualified_id,
          to_status: 'open',
          to_title: parent.title,
          author: 'user-a',
          created_at: '2026-08-01T12:00:00.000Z',
        },
      ],
      recurrences: [],
      history: [],
    }
    const onNavigate = vi.fn<(route: AppRoute) => void>()
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'inbox',
          issueUID: parent.uid,
          graph: false,
          filters: { status: ['open'], owner: [], label: [], relationship: [] },
        },
        snapshot: selected,
        loading: false,
        ...mutationProps(),
        onNavigate,
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    const links = screen.getByRole('region', { name: 'Links' })
    await fireEvent.click(within(links).getByText('1 closed'))
    await fireEvent.click(within(links).getByText('Closed child task'))
    expect(onNavigate).toHaveBeenLastCalledWith(
      expect.objectContaining({
        issueUID: '01J00000000000000000000009',
        filters: { status: ['open'], owner: [], label: [], relationship: [] },
      }),
    )
  })

  test('shows a failing project sync in the graph header', async () => {
    setGeneratedFetch(syncedProjectFetch({ pending_push_count: 3, has_sync_error: true }))
    const selected = snapshot()
    selected.selected = {
      state: 'available',
      issue: { ...selected.collection[0]!, body: 'Original body', revision: 3 },
      comments: [],
      labels: [],
      links: [],
      recurrences: [],
      history: [],
    }
    selected.graph = {
      issues: [...selected.collection],
      links: [],
      edges: [],
      unresolved_refs: [],
    }
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          projectUID: selected.catalog[0]!.project.uid,
          issueUID: '01J00000000000000000000001',
          graph: true,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: selected,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    const chip = await screen.findByRole('button', { name: 'Sync failed' })
    expect(chip.closest('header')).not.toBeNull()
  })

  test('renders the routed source graph and returns to the same selected list context', async () => {
    vi.stubGlobal(
      'ResizeObserver',
      class {
        observe(): void {}
        unobserve(): void {}
        disconnect(): void {}
      },
    )
    Object.defineProperty(window, 'matchMedia', {
      configurable: true,
      value: vi.fn(() => ({
        matches: false,
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
      })),
    })
    const selected = snapshot()
    selected.selected = {
      state: 'available',
      issue: { ...selected.collection[0]!, body: 'Original body', revision: 3 },
      comments: [],
      labels: [],
      links: [],
      recurrences: [],
      history: [],
    }
    const child = {
      ...selected.collection[0]!,
      uid: '01J00000000000000000000003',
      title: 'Child issue',
    }
    selected.graph = {
      issues: [...selected.collection, child],
      links: [],
      edges: [
        { from_uid: selected.collection[0]!.uid, to_uid: child.uid, kind: 'parent', layout: true },
      ],
      unresolved_refs: [],
    }
    const onNavigate = vi.fn<(route: AppRoute) => void>()

    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          issueUID: '01J00000000000000000000001',
          graph: true,
          filters: { status: [], owner: ['user-a'], label: [], relationship: [] },
        },
        snapshot: selected,
        loading: false,
        ...mutationProps(),
        onNavigate,
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    expect(screen.getByRole('region', { name: 'Reachable task graph' })).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: /Child issue/ }))
    expect(onNavigate).toHaveBeenCalledWith({
      kind: 'kata',
      issueUID: child.uid,
      graph: true,
      filters: { status: [], owner: ['user-a'], label: [], relationship: [] },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Back to task list' }))
    expect(onNavigate).toHaveBeenCalledWith({
      kind: 'kata',
      issueUID: '01J00000000000000000000001',
      graph: false,
      filters: { status: [], owner: ['user-a'], label: [], relationship: [] },
    })
  })

  test('keeps the list size after resizing a graph', async () => {
    vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockReturnValue({
      width: 1200,
      height: 900,
      x: 0,
      y: 0,
      top: 0,
      right: 1200,
      bottom: 900,
      left: 0,
      toJSON: () => ({}),
    })
    const selected = snapshot()
    selected.selected = {
      state: 'available',
      issue: { ...selected.collection[0]!, body: '', revision: 3 },
      comments: [],
      labels: [],
      links: [],
      recurrences: [],
      history: [],
    }
    selected.graph = {
      issues: [...selected.collection],
      links: [],
      edges: [],
      unresolved_refs: [],
    }
    const onPreferencesChange = vi.fn<(preferences: Preferences) => void>()
    const view = render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          issueUID: '01J00000000000000000000001',
          graph: true,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: selected,
        loading: false,
        preferences: {
          theme: 'system',
          columns: ['status', 'title'],
          splitDirection: 'horizontal',
          splitSize: 700,
          collapsedGroups: [],
          sidebarWidth: 240,
          sidebarCollapsed: false,
          boardCompact: false,
          collapsedBoardColumns: [],
          collapsedBoardParents: [],
          boardHighlightRemote: true,
        },
        onPreferencesChange,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    const handle = screen.getByRole('separator', { name: 'Resize Kata panes' })
    await fireEvent.keyDown(handle, { key: 'ArrowLeft' })
    expect(onPreferencesChange).not.toHaveBeenCalled()
    const preferences = {
      theme: 'system' as const,
      columns: ['status', 'title'],
      splitDirection: 'vertical' as const,
      splitSize: 700,
      collapsedGroups: [],
      sidebarWidth: 240,
      sidebarCollapsed: false,
      boardCompact: false,
      collapsedBoardColumns: [],
      collapsedBoardParents: [],
      boardHighlightRemote: true,
    }
    await view.rerender({ preferences })
    await waitFor(() => expect(handle.getAttribute('aria-valuenow')).toBe('600'))
    expect(handle.getAttribute('aria-orientation')).toBe('horizontal')
    await view.rerender({ preferences: { ...preferences, splitDirection: 'horizontal' } })
    await waitFor(() => expect(handle.getAttribute('aria-valuenow')).toBe('800'))
    await fireEvent.keyDown(handle, { key: 'ArrowLeft' })
    expect(handle.getAttribute('aria-valuenow')).toBe('784')
    await view.rerender({
      route: {
        kind: 'kata',
        issueUID: '01J00000000000000000000001',
        graph: false,
        filters: { status: [], owner: [], label: [], relationship: [] },
      },
    })
    expect(handle.isConnected).toBe(true)
    expect(handle.getAttribute('aria-valuenow')).toBe('700')
  })

  test.each([true, false])('offers Mark handled only to writers (writer: %s)', (canMutate) => {
    const selected = snapshot()
    selected.selected = {
      state: 'available',
      issue: { ...selected.collection[0]!, metadata: { 'work.attention': 'needs-human' } },
      comments: [],
      labels: [],
      links: [],
      recurrences: [],
      history: [],
    }

    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          issueUID: '01J00000000000000000000001',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: selected,
        loading: false,
        ...mutationProps({ canMutate, onMarkHandled: vi.fn(async () => true) }),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    const detail = within(screen.getByRole('region', { name: 'Task detail' }))
    expect(detail.queryByRole('button', { name: 'Mark handled' }) !== null).toBe(canMutate)
  })

  test('renders accepted selected authority and forwards detail edits', async () => {
    const selected = snapshot()
    selected.selected = {
      state: 'available',
      issue: {
        ...selected.collection[0]!,
        body: 'Original body',
        revision: 3,
        content_revision: 7,
      },
      comments: [],
      labels: [],
      links: [],
      recurrences: [],
      history: [],
    }
    const onEditIssue = vi.fn(async () => true)

    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          issueUID: '01J00000000000000000000001',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: selected,
        loading: false,
        ...mutationProps({ onEditIssue }),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    expect(screen.getByRole('region', { name: 'Task detail' })).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Edit title' }))
    await fireEvent.input(screen.getByLabelText('Edit title'), {
      target: { value: 'Updated example issue' },
    })
    await fireEvent.keyDown(screen.getByLabelText('Edit title'), { key: 'Enter' })

    expect(onEditIssue).toHaveBeenCalledWith('01J00000000000000000000001', {
      title: 'Updated example issue',
      expected_content_revision: 7,
    })
  })

  test('uses the persisted split orientation and exposes an accessible layout toggle', async () => {
    vi.stubGlobal(
      'ResizeObserver',
      class {
        observe(): void {}
        unobserve(): void {}
        disconnect(): void {}
      },
    )
    vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockReturnValue({
      width: 900,
      height: 700,
      x: 0,
      y: 0,
      top: 0,
      right: 900,
      bottom: 700,
      left: 0,
      toJSON: () => ({}),
    })
    const selected = snapshot()
    selected.selected = {
      state: 'available',
      issue: { ...selected.collection[0]!, body: '', revision: 3 },
      comments: [],
      labels: [],
      links: [],
      recurrences: [],
      history: [],
    }
    const onPreferencesChange = vi.fn<(preferences: Preferences) => void>()
    const view = render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          issueUID: '01J00000000000000000000001',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: selected,
        loading: false,
        preferences: {
          theme: 'system',
          columns: ['status', 'title'],
          splitDirection: 'horizontal',
          splitSize: 420,
          collapsedGroups: [],
          boardCompact: false,
          collapsedBoardColumns: [],
          collapsedBoardParents: [],
          boardHighlightRemote: true,
          sidebarWidth: 240,
          sidebarCollapsed: false,
        },
        onPreferencesChange,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    expect(screen.getByRole('separator', { name: 'Resize Kata panes' })).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Display' }))
    await fireEvent.click(screen.getByRole('radio', { name: 'Below list' }))
    expect(onPreferencesChange).toHaveBeenCalledWith(
      expect.objectContaining({ splitDirection: 'vertical', splitSize: 420 }),
    )
    await view.rerender({
      route: {
        kind: 'kata',
        view: 'settings',
        section: 'appearance',
        graph: false,
        filters: { status: [], owner: [], label: [], relationship: [] },
      },
    })
    await fireEvent.click(screen.getByRole('radio', { name: 'Light' }))
    expect(onPreferencesChange).toHaveBeenCalledWith(expect.objectContaining({ theme: 'light' }))
  })

  test('closing navigation for task capture closes the project form and keeps its name', async () => {
    vi.stubGlobal('matchMedia', (media: string) => ({
      matches: true,
      media,
      addEventListener() {},
      removeEventListener() {},
    }))
    const current = snapshot()
    current.catalog[0]!.project.metadata = { role: 'inbox' }
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: current,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Open navigation' }))
    let drawer = screen.getByRole('dialog', { name: 'Navigation' })
    // jsdom applies no CSS, so the sidebar hidden behind the drawer would still take focus.
    // eslint-disable-next-line @typescript-eslint/unbound-method -- called with `this` below
    const focus = HTMLElement.prototype.focus
    vi.spyOn(HTMLInputElement.prototype, 'focus').mockImplementation(function (this: HTMLElement) {
      if (!this.closest('.desktop-navigation')) focus.call(this)
    })
    await fireEvent.click(within(drawer).getByRole('button', { name: 'New project' }))
    await fireEvent.input(within(drawer).getByRole('textbox', { name: 'New project name' }), {
      target: { value: 'example-new-project' },
    })
    await fireEvent.click(within(drawer).getByRole('button', { name: 'New task' }))
    expect(screen.queryByRole('dialog', { name: 'Navigation' })).toBeNull()
    await fireEvent.keyDown(document, { key: 'Escape' })
    expect(screen.queryByRole('dialog', { name: 'New task' })).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Open navigation' }))
    drawer = screen.getByRole('dialog', { name: 'Navigation' })
    expect(within(drawer).queryByRole('textbox', { name: 'New project name' })).toBeNull()
    await fireEvent.click(within(drawer).getByRole('button', { name: 'New project' }))
    expect(
      within(drawer).getByRole<HTMLInputElement>('textbox', { name: 'New project name' }).value,
    ).toBe('example-new-project')
  })

  test.each(['settings', 'today'] as const)(
    'creates a task from %s without navigating away',
    async (view) => {
      const current = snapshot()
      current.catalog[0]!.project.metadata = { role: 'inbox' }
      const onCreateIssue = vi.fn(async () => {})
      const onNavigate = vi.fn<(route: AppRoute) => void>()
      render(AppShell, {
        props: {
          route: {
            kind: 'kata',
            view,
            graph: false,
            filters: { status: [], owner: [], label: [], relationship: [] },
          },
          snapshot: current,
          loading: false,
          ...mutationProps({ onCreateIssue }),
          onNavigate,
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      await fireEvent.click(screen.getByRole('button', { name: 'New task' }))
      const input = screen.getByRole('textbox', { name: 'Quick capture' })
      await fireEvent.input(input, { target: { value: 'Example task' } })
      await fireEvent.keyDown(input, { key: 'Enter' })
      await waitFor(() =>
        expect(onCreateIssue).toHaveBeenCalledWith(
          'Example task',
          undefined,
          '01J00000000000000000000002',
          undefined,
        ),
      )
      expect(onNavigate).not.toHaveBeenCalled()
    },
  )

  test.each([
    { name: 'the default daemon', props: {}, href: '/kata?view=all-open&issue=u1' },
    {
      name: 'a selected daemon',
      props: { activeDaemonID: 'example hub' },
      href: '/kata?view=all-open&issue=u1#daemon=example%20hub',
    },
    {
      name: 'a direct target',
      props: { activeDaemonID: 'example-hub', directDaemonTarget: true },
      href: '/kata?view=all-open&issue=u1#daemon=example-hub&direct=1',
    },
  ])('links a matching task on $name and opens it', async ({ props, href }) => {
    const current = snapshot()
    current.catalog[0]!.project.metadata = { role: 'inbox' }
    const candidates = [{ uid: 'u1', short_id: 'k-1', title: 'Buy milk' }]
    const onCreateIssue = vi
      .fn()
      .mockRejectedValueOnce(Object.assign(new Error('1 existing issue matches'), { candidates }))
    const onNavigate = vi.fn<(route: AppRoute) => void>()
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'settings',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: current,
        loading: false,
        ...mutationProps({ onCreateIssue }),
        onNavigate,
        onCreateProject: vi.fn(async () => ({ changed: true })),
        ...props,
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'New task' }))
    const dialog = screen.getByRole('dialog', { name: 'New task' })
    await fireEvent.input(within(dialog).getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Buy milk' },
    })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Add' }))
    const link = await within(dialog).findByRole('link', { name: /k-1\s+Buy milk/ })
    expect(link.getAttribute('href')).toBe(href)
    await fireEvent.click(link)
    expect(screen.queryByRole('dialog', { name: 'New task' })).toBeNull()
    expect(onNavigate).toHaveBeenLastCalledWith(
      expect.objectContaining({ kind: 'kata', view: 'all-open', issueUID: 'u1', graph: false }),
    )
  })

  test('matching links select the chosen task from a resolved short link', async () => {
    const current = snapshot()
    current.catalog[0]!.project.metadata = { role: 'inbox' }
    const candidates = [
      { uid: 'u1', short_id: 'k-1', title: 'Buy milk' },
      { uid: 'u2', short_id: 'k-2', title: 'Buy more milk' },
    ]
    const onCreateIssue = vi
      .fn()
      .mockRejectedValue(Object.assign(new Error('Matches'), { candidates }))
    const onNavigate = vi.fn<(route: AppRoute) => void>()
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          issueUID: 'u1',
          link: { scope: 'kata', issue: 'k-1' },
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: current,
        loading: false,
        ...mutationProps({ onCreateIssue }),
        onNavigate,
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'New task' }))
    const dialog = screen.getByRole('dialog', { name: 'New task' })
    await fireEvent.input(within(dialog).getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Buy milk' },
    })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Add' }))
    const link = await within(dialog).findByRole('link', { name: /k-2\s+Buy more milk/ })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Add' }))
    await waitFor(() => expect(onCreateIssue).toHaveBeenCalledTimes(2))
    expect(onCreateIssue.mock.calls.at(-1)![3]).toBe(true)
    expect(link.getAttribute('href')).toBe('/kata?view=all-open&issue=u2')
    await fireEvent.click(link)
    expect(onNavigate).toHaveBeenLastCalledWith(expect.objectContaining({ issueUID: 'u2' }))
    expect(onNavigate.mock.lastCall![0]).not.toHaveProperty('link')
  })

  test('the first-task field passes a repeated Add through with its project slot unused', async () => {
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    const candidates = [{ uid: 'u1', short_id: 'k-1', title: 'Buy milk' }]
    const onCreateIssue = vi
      .fn()
      .mockRejectedValueOnce(Object.assign(new Error('1 existing issue matches'), { candidates }))
      .mockResolvedValue(undefined)
    render(AppShell, {
      props: {
        route: inboxRoute(),
        snapshot: empty,
        loading: false,
        ...mutationProps({ onCreateIssue }),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({
          changed: true,
          project: { id: 7, uid: '01J00000000000000000000002' },
        })),
      },
    })

    const input = screen.getByRole('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Buy milk' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await screen.findByRole('status')
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(onCreateIssue).toHaveBeenCalledTimes(2))
    expect(onCreateIssue.mock.calls[1]![3]).toBe(true)
  })

  test.each(['from another view', 'with a typed project name', 'from the mobile drawer'] as const)(
    'New task with no projects opens the Inbox task field %s',
    async (start) => {
      if (start === 'from the mobile drawer')
        vi.stubGlobal('matchMedia', (media: string) => ({
          matches: true,
          media,
          addEventListener() {},
          removeEventListener() {},
        }))
      const empty = snapshot()
      empty.catalog = []
      empty.collection = []
      const onNavigate = vi.fn<(route: AppRoute) => void>()
      render(AppShell, {
        props: {
          route: start === 'from another view' ? { ...inboxRoute(), view: 'today' } : inboxRoute(),
          snapshot: empty,
          loading: false,
          ...mutationProps(),
          onNavigate,
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })

      if (start === 'from another view') {
        await fireEvent.click(screen.getByRole('button', { name: 'New task' }))
        expect(onNavigate).toHaveBeenLastCalledWith(
          expect.objectContaining({ kind: 'kata', view: 'inbox', graph: false }),
        )
        expect(screen.queryByRole('textbox', { name: 'New project name' })).toBeNull()
        return
      }
      if (start === 'with a typed project name') {
        await fireEvent.click(screen.getByRole('button', { name: 'New project' }))
        await fireEvent.input(screen.getByRole('textbox', { name: 'New project name' }), {
          target: { value: 'example-project' },
        })
        await fireEvent.click(screen.getByRole('button', { name: 'New task' }))
        expect(
          screen.getByRole<HTMLInputElement>('textbox', { name: 'New project name' }).value,
        ).toBe('example-project')
      } else {
        await fireEvent.click(screen.getByRole('button', { name: 'Open navigation' }))
        const drawer = screen.getByRole('dialog', { name: 'Navigation' })
        await fireEvent.click(within(drawer).getByRole('button', { name: 'New task' }))
        expect(screen.queryByRole('dialog', { name: 'Navigation' })).toBeNull()
      }
      const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
      await waitFor(() => expect(document.activeElement).toBe(input))
    },
  )

  test.each([
    {
      name: 'a project page',
      text: undefined,
      pick: undefined,
      shown: 'other-project',
      expected: '01J00000000000000000000003',
    },
    {
      name: 'a project page, choosing the Inbox',
      text: undefined,
      pick: 'example-project',
      shown: 'other-project',
      expected: '01J00000000000000000000002',
    },
    {
      name: 'a project page with a search',
      text: 'passport',
      pick: undefined,
      shown: 'example-project',
      expected: '01J00000000000000000000002',
    },
  ])('starts New task on $name', async ({ text, pick, shown, expected }) => {
    const current = snapshot()
    current.catalog[0]!.project.metadata = { role: 'inbox' }
    current.catalog.push({
      ...current.catalog[0]!,
      project: {
        ...current.catalog[0]!.project,
        id: 8,
        uid: '01J00000000000000000000003',
        name: 'other-project',
        metadata: {},
      },
    })
    const onCreateIssue = vi.fn(async () => {})
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          projectUID: '01J00000000000000000000003',
          graph: false,
          filters: {
            status: [],
            owner: [],
            label: [],
            relationship: [],
            ...(text ? { text } : {}),
          },
        },
        snapshot: current,
        loading: false,
        ...mutationProps({ onCreateIssue }),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'New task' }))
    const input = screen.getByRole('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Example task' } })
    await fireEvent.click(screen.getByRole('combobox', { name: `Project: ${shown}` }))
    if (pick) await fireEvent.click(screen.getByRole('option', { name: pick }))
    else await fireEvent.keyDown(input, { key: 'Escape' })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() =>
      expect(onCreateIssue).toHaveBeenCalledWith('Example task', undefined, expected, undefined),
    )
  })

  test('shows a rejected capture error once on Settings', async () => {
    const onCreateIssue = vi.fn().mockRejectedValue(new Error('validation: Action refused'))
    const accepted = snapshot()
    accepted.catalog[0]!.project.metadata = {
      ...(accepted.catalog[0]!.project.metadata ?? {}),
      role: 'inbox',
    }
    const view = render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'settings',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: accepted,
        loading: false,
        ...mutationProps({ onCreateIssue }),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'New task' }))
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'New example task' },
    })
    await fireEvent.keyDown(screen.getByRole('textbox', { name: 'Quick capture' }), {
      key: 'Enter',
    })

    expect(onCreateIssue).toHaveBeenCalledWith(
      'New example task',
      undefined,
      '01J00000000000000000000002',
      undefined,
    )
    await view.rerender({ mutationMessage: 'validation: Action refused' })
    await waitFor(() => expect(screen.getAllByText('validation: Action refused')).toHaveLength(1))
  })

  test('starting a first project expands a collapsed desktop sidebar', async () => {
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    const onPreferencesChange = vi.fn<(preferences: Preferences) => void>()
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: empty,
        loading: false,
        preferences: { ...defaultPreferences, sidebarCollapsed: true },
        onPreferencesChange,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    const collection = screen.getByRole('region', { name: 'Issues' })
    await fireEvent.click(within(collection).getByRole('button', { name: 'New project' }))

    expect(onPreferencesChange).toHaveBeenCalledWith(
      expect.objectContaining({ sidebarCollapsed: false }),
    )
  })

  test('collapsing and expanding the sidebar moves focus to the other toggle', async () => {
    const onPreferencesChange = vi.fn<(preferences: Preferences) => void>()
    const view = render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: snapshot(),
        loading: false,
        preferences: defaultPreferences,
        onPreferencesChange,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    const collapse = screen.getByRole('button', { name: 'Collapse sidebar' })
    collapse.focus()
    await fireEvent.click(collapse)
    await view.rerender({ preferences: onPreferencesChange.mock.lastCall![0] })
    const expand = screen.getByRole('button', { name: 'Expand sidebar' })
    await waitFor(() => expect(document.activeElement).toBe(expand))

    await fireEvent.click(expand)
    await view.rerender({ preferences: onPreferencesChange.mock.lastCall![0] })
    await waitFor(() =>
      expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Collapse sidebar' })),
    )
  })

  test.each([true, false])(
    'shows an arriving task while preserving a draft: %s',
    async (hasDraft) => {
      const initial = snapshot()
      initial.catalog = []
      initial.collection = []
      const onCreateIssue = vi.fn(async () => {})
      const view = render(AppShell, {
        props: {
          route: inboxRoute(),
          snapshot: initial,
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
          onCreateIssue,
        },
      })
      const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
      if (hasDraft) {
        await fireEvent.input(input, { target: { value: 'Renew passport' } })
      }
      const updated = snapshot()
      updated.collection[0]!.title = 'Fix build'
      updated.catalog[0]!.project.metadata.role = 'inbox'
      await view.rerender({ snapshot: updated })
      expect(screen.getByText('Fix build')).toBeTruthy()
      if (hasDraft) {
        expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' }).value).toBe(
          'Renew passport',
        )
        await fireEvent.keyDown(input, { key: 'Enter' })
        await waitFor(() =>
          expect(onCreateIssue).toHaveBeenCalledWith(
            'Renew passport',
            undefined,
            undefined,
            undefined,
          ),
        )
      } else {
        expect(screen.queryByRole('textbox', { name: 'Quick capture' })).toBeNull()
      }
    },
  )
  test('offers repository and agent setup only for an empty workspace on a local daemon', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText } })
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    const local = { id: 'local', url: '', local: true, default: true, auth: 'none' as const }
    const view = render(AppShell, {
      props: {
        route: inboxRoute(),
        snapshot: empty,
        loading: false,
        ...mutationProps(),
        daemons: [{ ...local, health: 'connected' as const }],
        activeDaemonID: 'local',
        repositoryLinkingAllowed: true,
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    const setup = () => [
      screen.queryByRole('region', { name: 'Link a Git repository' }),
      screen.queryByRole('region', { name: 'Set up with your coding agent' }),
      screen.queryByRole('navigation', { name: 'Kata documentation' }),
    ]
    expect(setup().every((element) => element !== null)).toBe(true)
    expect(screen.getByRole('region', { name: 'Add a task' })).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Copy kata init' }))
    expect(writeText).toHaveBeenCalledWith('kata init')

    // `kata init` on this machine cannot reach a remote daemon.
    await view.rerender({
      daemons: [
        {
          id: 'remote',
          url: 'https://daemon.example',
          default: true,
          auth: 'token',
          health: 'connected',
        },
      ],
      activeDaemonID: 'remote',
    })
    expect(setup().every((element) => element === null)).toBe(true)
    expect(screen.getByRole('textbox', { name: 'Quick capture' })).not.toBeNull()

    await view.rerender({
      daemons: [{ ...local, health: 'connected' }],
      activeDaemonID: 'local',
      snapshot: snapshot(),
    })
    expect(setup().every((element) => element === null)).toBe(true)
  })

  test('hides repository and agent setup when the CLI defaults to another daemon', () => {
    // Plain `kata init` follows config.toml's active daemon, not the daemon this
    // page selected, so a remote CLI default would put the project elsewhere.
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    render(AppShell, {
      props: {
        route: inboxRoute(),
        snapshot: empty,
        loading: false,
        ...mutationProps(),
        daemons: [
          { id: 'local', url: '', local: true, default: false, auth: 'none', health: 'connected' },
          {
            id: 'remote',
            url: 'https://daemon.example',
            default: true,
            auth: 'token',
            health: 'connected',
          },
        ],
        activeDaemonID: 'local',
        repositoryLinkingAllowed: false,
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    expect(screen.getByRole('region', { name: 'Add a task' })).not.toBeNull()
    expect(screen.queryByRole('region', { name: 'Link a Git repository' })).toBeNull()
    expect(screen.queryByRole('region', { name: 'Set up with your coding agent' })).toBeNull()
  })

  test('hides repository and agent setup on a server opened by its network address', () => {
    // A server with no daemon catalog lists itself as its own local daemon.
    vi.stubGlobal('location', new URL('http://192.0.2.10:7777/kata?view=inbox'))
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    render(AppShell, {
      props: {
        route: inboxRoute(),
        snapshot: empty,
        loading: false,
        ...mutationProps(),
        daemons: [
          { id: 'local', url: '', local: true, default: true, auth: 'none', health: 'connected' },
        ],
        activeDaemonID: 'local',
        repositoryLinkingAllowed: true,
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    expect(screen.getByRole('region', { name: 'Add a task' })).not.toBeNull()
    expect(screen.queryByRole('region', { name: 'Link a Git repository' })).toBeNull()
    expect(screen.queryByRole('region', { name: 'Set up with your coding agent' })).toBeNull()
  })

  test('keeps a first-task draft focused when the first task arrives', async () => {
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    const view = render(AppShell, {
      props: {
        route: inboxRoute(),
        snapshot: empty,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
    input.focus()
    await fireEvent.input(input, { target: { value: 'Example draft' } })

    await view.rerender({ snapshot: snapshot() })

    expect(screen.queryByRole('region', { name: 'Add a task' })).toBeNull()
    expect(document.activeElement).toBe(input)
    expect(input.value).toBe('Example draft')
  })

  test('keeps a GitHub retry available when a partial import adds tasks', async () => {
    const empty = snapshot()
    empty.collection = []
    let rejectImport!: (error: Error) => void
    const onImportGitHub = vi.fn(
      () =>
        new Promise<void>((_resolve, reject) => {
          rejectImport = reject
        }),
    )
    const view = render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'inbox',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: empty,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
        onImportGitHub,
      },
    })
    await fireEvent.input(screen.getByRole('textbox', { name: 'GitHub repository' }), {
      target: { value: 'dana/site' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Bring in' }))
    await view.rerender({ snapshot: snapshot() })
    rejectImport(new Error('GitHub sync failed'))
    expect(await screen.findByRole('button', { name: 'Retry GitHub import' })).toBeTruthy()
    expect(screen.getByRole('alert').textContent).toContain('GitHub sync failed')
    expect(screen.queryByText(/gh auth login/)).toBeNull()
  })

  function renderFailedImport() {
    const empty = snapshot()
    empty.collection = []
    const rejects: ((error: Error) => void)[] = []
    const onImportGitHub = vi.fn(
      () =>
        new Promise<void>((_resolve, reject) => {
          rejects.push(reject)
        }),
    )
    const view = render(AppShell, {
      props: {
        route: inboxRoute(),
        snapshot: empty,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
        onImportGitHub,
      },
    })
    return { view, rejects, onImportGitHub }
  }

  async function bringIn(): Promise<void> {
    await fireEvent.input(screen.getByRole('textbox', { name: 'GitHub repository' }), {
      target: { value: 'dana/site' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Bring in' }))
  }

  test.each([
    [
      'the Inbox is filtered to no results',
      async (view: ReturnType<typeof renderFailedImport>['view']) => {
        const filtered = snapshot()
        filtered.collection = []
        await view.rerender({
          snapshot: filtered,
          route: {
            ...inboxRoute(),
            filters: { status: [], owner: [], label: ['no-such-label'], relationship: [] },
          },
        })
      },
    ],
    [
      'a first-task draft keeps the form open over tasks',
      async (view: ReturnType<typeof renderFailedImport>['view']) => {
        await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
          target: { value: 'Example draft' },
        })
        await view.rerender({ snapshot: snapshot() })
      },
    ],
  ])('dismisses an import error once %s', async (_state, arrange) => {
    const { view, rejects, onImportGitHub } = renderFailedImport()
    await bringIn()
    await arrange(view)
    rejects[0]!(new Error('GitHub sync failed'))

    await waitFor(() =>
      expect(screen.getAllByRole('alert').map((alert) => alert.textContent?.trim())).toEqual([
        expect.stringContaining('GitHub sync failed'),
      ]),
    )
    await fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }))
    expect(screen.queryByRole('alert')).toBeNull()
    expect(onImportGitHub).toHaveBeenCalledTimes(1)
  })

  test('does not accept the repository again while its import runs', async () => {
    const { rejects, onImportGitHub } = renderFailedImport()
    await bringIn()

    const field = screen.getByRole<HTMLInputElement>('textbox', { name: 'GitHub repository' })
    const button = screen.getByRole('button', { name: 'Bring in' })
    expect(field.disabled).toBe(true)
    expect(button.getAttribute('aria-busy')).toBe('true')
    expect(button.getAttribute('aria-disabled')).toBe('true')
    await fireEvent.click(button)
    expect(onImportGitHub).toHaveBeenCalledTimes(1)

    rejects[0]!(new Error('GitHub sync failed'))
    await waitFor(() => expect(field.disabled).toBe(false))
    expect(button.getAttribute('aria-busy')).toBeNull()
  })

  test('offers GitHub import in an unfiltered empty Inbox and keeps errors retryable', async () => {
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    const rejects: ((error: Error) => void)[] = []
    const onImportGitHub = vi
      .fn()
      .mockRejectedValueOnce(
        new Error('no GitHub credentials: run `gh auth login --hostname github.com`'),
      )
      .mockImplementation(
        () =>
          new Promise<void>((_resolve, reject) => {
            rejects.push(reject)
          }),
      )
    const route = {
      kind: 'kata' as const,
      view: 'inbox' as const,
      graph: false,
      filters: { status: [], owner: [], label: [], relationship: [] },
    }
    const view = render(AppShell, {
      props: {
        route,
        snapshot: empty,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
        onImportGitHub,
      },
    })
    const field = screen.getByRole<HTMLInputElement>('textbox', { name: 'GitHub repository' })
    const options = screen.getByText('Show me around').closest('.first-run-options')
    expect(options).not.toBeNull()
    expect(options?.contains(field)).toBe(true)
    expect(field.placeholder).toBe('dana/site')
    expect(
      screen.getByText('Uses your GitHub CLI sign-in; the Inbox shows the open ones'),
    ).toBeTruthy()
    expect(screen.queryByText(/gh auth login/)).toBeNull()
    await fireEvent.input(field, { target: { value: 'dana/site' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Bring in' }))
    expect((await screen.findByRole('alert')).textContent).toContain(
      'gh auth login --hostname github.com',
    )
    expect(field.value).toBe('dana/site')
    await waitFor(() =>
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Bring in' }).disabled).toBe(
        false,
      ),
    )
    await fireEvent.click(screen.getByRole('button', { name: 'Bring in' }))
    await waitFor(() => expect(onImportGitHub).toHaveBeenCalledTimes(2))
    await view.rerender({ snapshot: snapshot() })
    rejects[0]!(new Error('GitHub sync failed'))
    await fireEvent.click(await screen.findByRole('button', { name: 'Retry GitHub import' }))
    expect(onImportGitHub).toHaveBeenCalledTimes(3)
    expect(screen.queryByRole('alert')).toBeNull()
    rejects[1]!(new Error('GitHub rate limit'))
    await waitFor(() =>
      expect(screen.getByRole('alert').textContent).toContain('GitHub rate limit'),
    )
    await fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }))
    expect(screen.queryByRole('alert')).toBeNull()
    expect(onImportGitHub).toHaveBeenCalledTimes(3)
    await view.rerender({
      snapshot: empty,
      route: { ...route, filters: { ...route.filters, text: 'not found' } },
    })
    expect(screen.queryByRole('textbox', { name: 'GitHub repository' })).toBeNull()
  })

  test('keeps a refused first task and retries in the created Inbox project', async () => {
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    const project = { id: 7, uid: 'created-inbox' }
    const onCreateProject = vi.fn(async () => ({ changed: true, project }))
    const submission = Promise.withResolvers<void>()
    const onCreateIssue = vi
      .fn()
      .mockReturnValueOnce(submission.promise)
      .mockResolvedValueOnce(undefined)
    const view = render(AppShell, {
      props: {
        route: inboxRoute(),
        snapshot: empty,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject,
        onCreateIssue,
      },
    })
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Renew passport' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(onCreateIssue).toHaveBeenCalledTimes(1))
    expect(onCreateIssue).toHaveBeenCalledWith('Renew passport', undefined, project, undefined)
    const created = snapshot()
    created.collection = []
    created.catalog[0]!.stats!.Open = 0
    created.catalog[0]!.project.metadata.role = 'inbox'
    await view.rerender({ snapshot: created, mutationMessage: 'Task refused' })
    submission.reject(new Error('Task refused'))
    await waitFor(() => expect(input.disabled).toBe(false))
    expect(screen.getAllByRole('alert')).toHaveLength(1)
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(onCreateIssue).toHaveBeenCalledTimes(2))
    expect(onCreateProject).toHaveBeenCalledTimes(1)
  })

  test('preserves the first task draft through stale, loading, and route changes', async () => {
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    const view = render(AppShell, {
      props: {
        route: inboxRoute(),
        snapshot: empty,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(),
      },
    })
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Renew passport' } })
    await view.rerender({ stale: true, canMutate: false, mutationMessage: 'Connection lost' })
    expect(screen.getByRole('textbox', { name: 'Quick capture' })).toBe(input)
    expect(input.value).toBe('Renew passport')
    expect(input.disabled).toBe(true)
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Add' }).disabled).toBe(true)
    await view.rerender({ stale: false, loading: true })
    expect(screen.getByRole('textbox', { name: 'Quick capture' })).toBe(input)
    expect(input.value).toBe('Renew passport')
    expect(input.disabled).toBe(true)
    await view.rerender({ loading: false, canMutate: true })
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' }).value).toBe(
      'Renew passport',
    )
    expect(input.disabled).toBe(false)
    await view.rerender({
      route: {
        kind: 'kata',
        view: 'all-open',
        graph: false,
        filters: { status: [], owner: [], label: [], relationship: [] },
      },
    })
    expect(screen.queryByRole('textbox', { name: 'Quick capture' })).toBeNull()
    await view.rerender({ route: inboxRoute() })
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' }).value).toBe(
      'Renew passport',
    )
  })

  test('restores a first task after remount and clears it after submission', async () => {
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    const props = {
      route: inboxRoute(),
      snapshot: empty,
      loading: false,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
      onCreateIssue: vi.fn(async () => {}),
    }
    const first = render(AppShell, { props })
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Renew passport' },
    })
    first.unmount()
    const second = render(AppShell, { props })
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
    expect(input.value).toBe('Renew passport')
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(input.value).toBe(''))
    second.unmount()
    render(AppShell, { props })
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' }).value).toBe('')
  })

  test("doesn't move a restored new task when its default project is gone", async () => {
    const current = snapshot()
    current.catalog[0]!.project.metadata = { role: 'inbox' }
    const props = {
      route: inboxRoute(),
      snapshot: current,
      loading: false,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const first = render(AppShell, { props })
    await fireEvent.click(screen.getByRole('button', { name: 'New task' }))
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Renew passport' },
    })
    first.unmount()

    const later = snapshot()
    later.catalog[0]!.project = { ...later.catalog[0]!.project, id: 9, uid: 'other' }
    later.collection = []
    render(AppShell, { props: { ...props, snapshot: later } })

    const dialog = screen.getByRole('dialog', { name: 'New task' })
    expect(within(dialog).getByRole<HTMLButtonElement>('button', { name: 'Add' }).disabled).toBe(
      true,
    )
  })

  test('keeps a restored new task in the only project once an Inbox appears', async () => {
    const onCreateIssue = vi.fn(async () => {})
    const props = {
      route: inboxRoute(),
      snapshot: snapshot(),
      loading: false,
      ...mutationProps({ onCreateIssue }),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const first = render(AppShell, { props })
    await fireEvent.click(screen.getByRole('button', { name: 'New task' }))
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Renew passport' },
    })
    first.unmount()

    const later = snapshot()
    later.catalog.push({
      ...later.catalog[0]!,
      project: {
        ...later.catalog[0]!.project,
        id: 8,
        uid: 'inbox',
        name: 'Inbox',
        metadata: { role: 'inbox' },
      },
    })
    render(AppShell, { props: { ...props, snapshot: later } })
    await fireEvent.keyDown(screen.getByRole('textbox', { name: 'Quick capture' }), {
      key: 'Enter',
    })

    await waitFor(() =>
      expect(onCreateIssue).toHaveBeenCalledWith(
        'Renew passport',
        undefined,
        props.snapshot.catalog[0]!.project.uid,
        undefined,
      ),
    )
  })

  describe('a New task dialog closed with text in it', () => {
    const input = () => screen.queryByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
    const open = () => fireEvent.click(screen.getByRole('button', { name: 'New task' }))
    const props = () => ({
      route: inboxRoute(),
      snapshot: snapshot(),
      loading: false,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    })

    test.each(['Escape', 'Cancel'])('keeps it after %s and a reload', async (how) => {
      const close = () =>
        how === 'Cancel'
          ? fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
          : fireEvent.keyDown(input()!, { key: 'Escape' })
      const first = render(AppShell, { props: props() })
      await open()
      await fireEvent.input(input()!, { target: { value: 'Renew passport' } })
      await close()
      expect(input()).toBeNull()
      await open()
      expect(input()?.value).toBe('Renew passport')
      await close()
      first.unmount()

      render(AppShell, { props: props() })
      expect(input()).toBeNull()
      await open()
      expect(input()?.value).toBe('Renew passport')
    })

    test.each(['open', 'closed'])(
      'keeps its project when another opens while %s',
      async (state) => {
        const current = snapshot()
        current.catalog.push({
          ...current.catalog[0]!,
          project: { ...current.catalog[0]!.project, id: 8, uid: 'other', name: 'other-project' },
        })
        const at = (projectUID: string) => ({
          ...props(),
          snapshot: current,
          route: {
            kind: 'kata' as const,
            projectUID,
            graph: false,
            filters: { status: [], owner: [], label: [], relationship: [] },
          },
        })
        const view = render(AppShell, { props: at('other') })
        await open()
        await fireEvent.input(input()!, { target: { value: 'Renew passport' } })
        if (state === 'closed') await fireEvent.keyDown(input()!, { key: 'Escape' })
        await view.rerender(at(current.catalog[0]!.project.uid))
        if (state === 'closed') await open()
        expect(screen.getByRole('combobox', { name: 'Project: other-project' })).toBeTruthy()
      },
    )

    test('forgets it only on Discard', async () => {
      const first = render(AppShell, { props: props() })
      await open()
      expect(screen.queryByRole('button', { name: 'Discard' })).toBeNull()
      await fireEvent.input(input()!, { target: { value: 'Renew passport' } })
      await fireEvent.click(screen.getByRole('button', { name: 'Discard' }))
      expect(input()).toBeNull()
      await open()
      expect(input()?.value).toBe('')
      first.unmount()
      render(AppShell, { props: props() })
      expect(input()).toBeNull()
    })
  })

  test("doesn't turn a restored new task into a subtask of a task-restricted sign-in", async () => {
    const onCreateIssue = vi.fn(async () => {})
    const props = {
      route: inboxRoute(),
      snapshot: snapshot(),
      loading: false,
      ...mutationProps({ onCreateIssue }),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const first = render(AppShell, { props })
    await fireEvent.click(screen.getByRole('button', { name: 'New task' }))
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Renew passport' },
    })
    first.unmount()

    const scoped = snapshot()
    scoped.capabilities.scope = {
      kind: 'issue_subtree',
      project_uid: 'project-other',
      root_issue_uid: 'issue-other',
    }
    scoped.selected = {
      state: 'available',
      issue: {
        ...scoped.collection[0]!,
        uid: 'issue-other',
        project_id: 9,
        project_uid: 'project-other',
        body: '',
        revision: 1,
      },
      comments: [],
      labels: [],
      links: [],
      recurrences: [],
      history: [],
    }
    render(AppShell, {
      props: {
        ...props,
        route: {
          kind: 'kata',
          issueUID: 'issue-other',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: scoped,
      },
    })

    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
    expect(input.value).toBe('Renew passport')
    await fireEvent.keyDown(input, { key: 'Enter' })

    await waitFor(() =>
      expect(onCreateIssue).toHaveBeenCalledWith('Renew passport', undefined, undefined, undefined),
    )
  })

  test('keeps first task drafts by server and account through a sign-in renewal', async () => {
    sessionStorage.setItem(sessionStorageKey, JSON.stringify({ session: 'one', csrf: 'csrf' }))
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    const props = {
      route: inboxRoute(),
      snapshot: empty,
      loading: false,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const view = render(AppShell, { props: { ...props, activeDaemonID: 'one' } })
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'First server' },
    })
    await view.rerender({ activeDaemonID: 'two' })
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' }).value).toBe('')
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Second server' },
    })
    await view.rerender({ activeDaemonID: 'one' })
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' }).value).toBe(
      'First server',
    )
    view.unmount()
    clearSessionCredentials()
    sessionStorage.setItem(sessionStorageKey, JSON.stringify({ session: 'two', csrf: 'csrf' }))
    const other = snapshot()
    other.catalog = []
    other.collection = []
    other.capabilities.account = 'another-account'
    const otherView = render(AppShell, {
      props: { ...props, snapshot: other, activeDaemonID: 'one' },
    })
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' }).value).toBe('')
    otherView.unmount()
    render(AppShell, { props: { ...props, activeDaemonID: 'one' } })
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' }).value).toBe(
      'First server',
    )
  })

  test('restores a draft written after automatic session renewal', async () => {
    sessionStorage.setItem(sessionStorageKey, JSON.stringify({ session: 'old', csrf: 'csrf' }))
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    const props = {
      route: inboxRoute(),
      snapshot: empty,
      loading: false,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const view = render(AppShell, { props })
    clearSessionCredentials()
    await view.rerender({ draftFenceGeneration: 1 })
    sessionStorage.setItem(sessionStorageKey, JSON.stringify({ session: 'new', csrf: 'csrf' }))
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Draft after renewal' },
    })
    view.unmount()
    render(AppShell, { props })
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' }).value).toBe(
      'Draft after renewal',
    )
  })

  test.each(['readOnly', 'writable', 'scoped'])(
    'keeps the project prompt when %s blocks first-run capture',
    (gate) => {
      const empty = snapshot()
      empty.catalog = []
      empty.collection = []
      if (gate === 'writable') empty.capabilities.writable = false
      if (gate === 'scoped')
        empty.capabilities.scope = {
          kind: 'issue_subtree',
          project_uid: 'project-example',
          root_issue_uid: 'issue-example',
        }
      render(AppShell, {
        props: {
          route: inboxRoute(),
          snapshot: empty,
          loading: false,
          ...mutationProps({ readOnly: gate === 'readOnly' }),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
        },
      })
      expect(screen.getByText('No projects yet')).toBeTruthy()
      expect(screen.queryByRole('textbox', { name: 'Quick capture' })).toBeNull()
    },
  )

  test.each(['closed', 'scheduled'])('offers capture when other tasks are %s', (kind) => {
    const current = snapshot()
    if (kind === 'closed') {
      current.collection = []
      current.catalog[0]!.stats!.Open = 0
      current.catalog[0]!.stats!.Closed = 1
    } else {
      current.collection[0]!.metadata = { scheduled_on: '2999-01-01' }
    }
    render(AppShell, {
      props: {
        route: inboxRoute(),
        snapshot: current,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    expect(screen.getByRole('textbox', { name: 'Quick capture' })).toBeTruthy()
    expect(screen.queryByText('Your Inbox is empty')).toBeNull()
    expect(screen.queryByText('Show me around')).toBeNull()
    expect(screen.getByText('No tasks')).toBeTruthy()
  })

  test('does not offer capture for a filtered empty Inbox', () => {
    const current = snapshot()
    current.collection = []
    current.catalog[0]!.stats!.Open = 0
    const route = inboxRoute()
    if (route.kind !== 'kata') throw new Error('Expected a Kata route')
    route.filters.owner = ['someone']
    render(AppShell, {
      props: {
        route,
        snapshot: current,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    expect(screen.queryByRole('textbox', { name: 'Quick capture' })).toBeNull()
    expect(screen.getByText('No tasks match')).toBeTruthy()
  })

  test('distinguishes empty projects from empty tasks and keeps refused capture closed', async () => {
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    const onCreateProject = vi.fn(async () => {
      throw new Error('Project creation refused')
    })
    const view = render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: empty,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject,
      },
    })
    const collection = screen.getByRole('region', { name: 'Issues' })
    expect(within(collection).getByText('No projects yet')).not.toBeNull()
    await fireEvent.click(within(collection).getByRole('button', { name: 'New project' }))
    const input = screen.getByRole('textbox', { name: 'New project name' })
    await fireEvent.input(input, { target: { value: 'example-project' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(onCreateProject).toHaveBeenCalledWith('example-project'))
    await expect(onCreateProject.mock.results[0]!.value).rejects.toThrow()
    expect(screen.queryByRole('textbox', { name: 'Quick capture' })).toBeNull()
    const existing = snapshot()
    existing.collection = []
    await view.rerender({ snapshot: existing })
    expect(within(collection).getByText('No tasks')).not.toBeNull()
    expect(screen.queryByText('No projects yet')).toBeNull()
    await view.rerender({ snapshot: empty, loading: true })
    expect(screen.queryByText('No projects yet')).toBeNull()
  })

  test('opens the folder picker from the empty page on an owner-local session', async () => {
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    Object.assign(empty.capabilities, { auth_kind: 'web_local' })
    const props = {
      route: inboxRoute(),
      snapshot: empty,
      loading: false,
      ...mutationProps(),
      daemons: [
        {
          id: 'local',
          url: '',
          local: true,
          default: true,
          auth: 'none' as const,
          health: 'connected' as const,
        },
      ],
      activeDaemonID: 'local',
      repositoryLinkingAllowed: true,
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
      onListFolders: vi.fn(async () => ({ path: '/example', folders: [] })),
      onLinkRepository: vi.fn(async () => ({ projectUID: 'project-linked' })),
    }
    const view = render(AppShell, { props })
    const card = screen.getByRole('region', { name: 'Link a Git repository' })
    expect(within(card).queryByRole('button', { name: 'Copy kata init' })).toBeNull()
    await fireEvent.click(within(card).getByRole('button', { name: 'Add repository' }))
    expect(screen.getByRole('dialog', { name: 'Add repository' })).not.toBeNull()
    await waitFor(() => expect(props.onListFolders).toHaveBeenCalled())

    await view.rerender({ mutationPending: true })
    const blocked = within(screen.getByRole('region', { name: 'Link a Git repository' })).getByRole(
      'button',
      { name: 'Add repository' },
    )
    expect(blocked.getAttribute('aria-disabled')).toBe('true')
    const reasonID = blocked.getAttribute('aria-describedby')!
    expect(document.getElementById(reasonID)?.textContent).toBe(
      'Wait for the current change to finish.',
    )
  })

  test.each([
    ['a token session', 'static_token', undefined, 'local', true, true],
    ['a remote daemon', 'web_local', 'team', 'local', true, true],
    ['the page daemon', 'web_local', 'local', 'local', true, false],
    ['the page daemon under a remote default', 'web_local', 'local', 'team', true, true],
    // An active local profile omitted from the roster leaves only the
    // synthesized local fallback, which the link endpoint still rejects.
    ['a local fallback the gateway will not link', 'web_local', 'local', 'local', false, true],
  ])(
    'offers Add repository only on owner-local sessions with a local default: %s',
    (_, authKind, daemonID, defaultID, linkingAllowed, hidden) => {
      const empty = snapshot()
      empty.catalog = []
      empty.collection = []
      Object.assign(empty.capabilities, { auth_kind: authKind })
      render(AppShell, {
        props: {
          route: {
            kind: 'kata',
            view: 'all-open',
            graph: false,
            filters: { status: [], owner: [], label: [], relationship: [] },
          },
          snapshot: empty,
          loading: false,
          daemons: [
            {
              id: 'local',
              url: 'http://127.0.0.1:7777',
              default: defaultID === 'local',
              local: true,
              auth: 'none',
              health: 'connected',
            },
            {
              id: 'team',
              url: 'https://kata.example.com',
              default: defaultID === 'team',
              auth: 'token',
              health: 'connected',
            },
          ],
          activeDaemonID: daemonID,
          repositoryLinkingAllowed: linkingAllowed,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
          onListFolders: vi.fn(async () => ({ path: '/', folders: [] })),
          onLinkRepository: vi.fn(async () => ({ projectUID: 'project-linked' })),
        },
      })

      expect(screen.queryAllByRole('button', { name: 'Add repository' })).toHaveLength(
        hidden ? 0 : 2,
      )
    },
  )

  test('clears the repository draft when browser authority changes', async () => {
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    Object.assign(empty.capabilities, { auth_kind: 'web_local' })
    const onLinkRepository = vi.fn(async () => ({ projectUID: 'project-linked' }))
    const view = render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: empty,
        loading: false,
        repositoryLinkingAllowed: true,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
        onListFolders: vi.fn(async () => ({ path: '/example', folders: [] })),
        onLinkRepository,
      },
    })
    await fireEvent.click(screen.getAllByRole('button', { name: 'Add repository' })[0]!)
    const dialog = screen.getByRole('dialog', { name: 'Add repository' })
    await waitFor(() =>
      expect(
        within(dialog).getByRole<HTMLInputElement>('textbox', { name: 'Folder path' }).value,
      ).toBe('/example'),
    )
    await fireEvent.input(within(dialog).getByRole('textbox', { name: 'Folder path' }), {
      target: { value: '/example/repo' },
    })
    await fireEvent.input(within(dialog).getByRole('combobox', { name: 'Project' }), {
      target: { value: 'example-project' },
    })
    await view.rerender({ draftFenceGeneration: 1 })
    const resetDialog = screen.getByRole('dialog', { name: 'Add repository' })
    expect(
      within(resetDialog).getByRole<HTMLInputElement>('combobox', { name: 'Project' }).value,
    ).toBe('')
    await waitFor(() =>
      expect(
        within(resetDialog).getByRole<HTMLInputElement>('textbox', { name: 'Folder path' }).value,
      ).toBe('/example'),
    )
    expect(
      within(resetDialog).getByRole<HTMLButtonElement>('button', { name: 'Link' }).disabled,
    ).toBe(true)
    expect(onLinkRepository).not.toHaveBeenCalled()
  })

  test('discards a pending home folder lookup when browser authority changes', async () => {
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    Object.assign(empty.capabilities, { auth_kind: 'web_local' })
    let resolveLookup!: (value: { path: string; folders: [] }) => void
    const lookup = new Promise<{ path: string; folders: [] }>(
      (resolve) => (resolveLookup = resolve),
    )
    const onListFolders = vi.fn((path?: string) =>
      path === '~/repo' ? lookup : Promise.resolve({ path: '/example', folders: [] }),
    )
    const onLinkRepository = vi.fn(async () => ({ projectUID: 'project-linked' }))
    const view = render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: empty,
        loading: false,
        repositoryLinkingAllowed: true,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
        onListFolders,
        onLinkRepository,
      },
    })
    await fireEvent.click(screen.getAllByRole('button', { name: 'Add repository' })[0]!)
    const dialog = screen.getByRole('dialog', { name: 'Add repository' })
    await waitFor(() => expect(onListFolders).toHaveBeenCalled())
    await fireEvent.input(within(dialog).getByRole('textbox', { name: 'Folder path' }), {
      target: { value: '~/repo' },
    })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Link' }))
    expect(onListFolders).toHaveBeenCalledWith('~/repo')
    await view.rerender({ draftFenceGeneration: 1 })
    resolveLookup({ path: '/example/repo', folders: [] })
    await lookup
    await new Promise((resolve) => setTimeout(resolve, 0))
    expect(onLinkRepository).not.toHaveBeenCalled()
    const resetDialog = screen.getByRole('dialog', { name: 'Add repository' })
    expect(
      within(resetDialog).getByRole<HTMLButtonElement>('button', { name: 'Link' }).disabled,
    ).toBe(true)
  })

  test.each([
    { layout: 'list', board: false },
    { layout: 'board', board: true },
  ])(
    'opens a linked project and shows the link warning as status in $layout view',
    async ({ board }) => {
      const empty = snapshot()
      empty.catalog = []
      empty.collection = []
      Object.assign(empty.capabilities, { auth_kind: 'web_local' })
      const warning = 'Add .kata.local.toml to .gitignore manually.'
      const onNavigate = vi.fn()
      const onLinkRepository = vi.fn(async () => ({ projectUID: 'project-linked', warning }))
      const view = render(AppShell, {
        props: {
          route: {
            kind: 'kata',
            view: 'all-open',
            graph: false,
            ...(board ? { board: true as const } : {}),
            filters: { status: [], owner: [], label: [], relationship: [] },
          },
          snapshot: empty,
          loading: false,
          repositoryLinkingAllowed: true,
          ...mutationProps(),
          onNavigate,
          onCreateProject: vi.fn(async () => ({ changed: true })),
          onListFolders: vi.fn(async (path?: string) =>
            path
              ? { path, folders: [] }
              : {
                  path: '/example',
                  folders: [{ name: 'example-repo', path: '/example/example-repo' }],
                },
          ),
          onLinkRepository,
        },
      })
      await fireEvent.click(screen.getAllByRole('button', { name: 'Add repository' })[0]!)
      const dialog = screen.getByRole('dialog', { name: 'Add repository' })
      await fireEvent.click(await within(dialog).findByRole('button', { name: 'example-repo' }))
      await fireEvent.click(within(dialog).getByRole('button', { name: 'Link' }))
      await waitFor(() =>
        expect(screen.queryByRole('dialog', { name: 'Add repository' })).toBeNull(),
      )
      expect(onLinkRepository).toHaveBeenCalledWith('/example/example-repo', undefined)
      expect(onNavigate).toHaveBeenCalledWith(
        expect.objectContaining({
          kind: 'kata',
          projectUID: 'project-linked',
          ...(board ? { board: true } : {}),
        }),
      )
      expect(screen.queryByText(warning)).toBeNull()
      await view.rerender({
        route: {
          kind: 'kata',
          projectUID: 'project-linked',
          graph: false,
          ...(board ? { board: true as const } : {}),
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
      })
      expect(screen.getByText(warning).getAttribute('role')).toBe('status')
      expect(screen.queryByRole('alert')).toBeNull()
    },
  )

  test('renders daemon selection and recovery status inside stable workspace chrome', async () => {
    const onSelectDaemon = vi.fn()
    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: snapshot(),
        loading: false,
        ...mutationProps(),
        daemons: [
          {
            id: 'example-local',
            url: '',
            default: true,
            auth: 'none',
            health: 'connected',
          },
        ],
        activeDaemonID: 'example-local',
        reconnecting: true,
        stale: true,
        onSelectDaemon,
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    expect(screen.getByRole('status', { name: 'Kata daemon status' }).textContent).toContain(
      'Reconnecting…',
    )
    expect(screen.getByRole('status', { name: 'Active connection' }).textContent).toContain(
      'Workspace data may be out of date. Editing is paused.',
    )
  })

  test('passes mutation authority to project creation controls', async () => {
    const view = render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          view: 'all-open',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: snapshot(),
        loading: false,
        ...mutationProps({ canMutate: false }),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    const create = () => screen.getByRole('button', { name: 'New project' })
    expect(create().getAttribute('aria-disabled')).toBe('true')

    await view.rerender({ canMutate: true, mutationPending: true })
    expect(create().getAttribute('aria-disabled')).toBe('true')
    expect(
      screen.getByRole('button', {
        name: 'New project',
        description: 'Wait for the current change to finish.',
      }),
    ).not.toBeNull()

    await view.rerender({ mutationPending: false })
    expect(create().getAttribute('aria-disabled')).toBeNull()
    const empty = snapshot()
    empty.catalog = []
    empty.collection = []
    await view.rerender({ snapshot: empty, canMutate: false, stale: true })
    expect(
      within(screen.getByRole('region', { name: 'Issues' }))
        .getByRole('button', {
          name: 'New project',
          description: 'Editing is paused while workspace data may be out of date.',
        })
        .getAttribute('aria-disabled'),
    ).toBe('true')
  })

  test('names the current issue, project, or view in the tab', async () => {
    const current = snapshot()
    const filters = { status: [], owner: [], label: [], relationship: [] }
    const view = render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          issueUID: '01J00000000000000000000001',
          graph: false,
          filters,
        },
        snapshot: current,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    await waitFor(() => expect(document.title).toBe('Issue · Kata'))
    current.selected = {
      state: 'available',
      issue: current.collection[0]!,
      comments: [],
      labels: [],
      links: [],
      recurrences: [],
      history: [],
    }
    await view.rerender({ snapshot: current })
    await waitFor(() => expect(document.title).toBe('Example issue (example-project#a1) · Kata'))
    await view.rerender({
      route: { kind: 'kata', projectUID: '01J00000000000000000000002', graph: false, filters },
    })
    await waitFor(() => expect(document.title).toBe('example-project · Kata'))
    await view.rerender({
      route: {
        kind: 'kata',
        view: 'today',
        projectUID: '01J00000000000000000000002',
        graph: false,
        filters,
      },
    })
    await waitFor(() => expect(document.title).toBe('Today · example-project · Kata'))
    await view.rerender({
      route: {
        kind: 'kata',
        view: 'inbox',
        projectUID: '01J00000000000000000000002',
        graph: false,
        filters,
      },
    })
    await waitFor(() => expect(document.title).toBe('Inbox · example-project · Kata'))
    await view.rerender({ route: { kind: 'kata', view: 'inbox', graph: false, filters } })
    await waitFor(() => expect(document.title).toBe('Inbox · Kata'))
    await view.rerender({ route: { kind: 'kata', view: 'all-open', graph: false, filters } })
    await waitFor(() => expect(document.title).toBe('All open · Kata'))
    await view.rerender({ route: { kind: 'kata', view: 'settings', graph: false, filters } })
    await waitFor(() => expect(document.title).toBe('Settings · Kata'))
    const issueRoute = {
      kind: 'kata' as const,
      issueUID: '01J00000000000000000000003',
      graph: false,
      filters,
    }
    current.selected = {
      state: 'missing',
      comments: [],
      labels: [],
      links: [],
      recurrences: [],
      history: [],
    }
    await view.rerender({ route: issueRoute, snapshot: current })
    await waitFor(() =>
      expect(document.title).toBe('Issue unavailable 01J00000000000000000000003 · Kata'),
    )
    current.selected = { ...current.selected, state: 'archived' }
    await view.rerender({ snapshot: current })
    await waitFor(() =>
      expect(document.title).toBe('Archived issue 01J00000000000000000000003 · Kata'),
    )
  })

  test('keeps the canonical issue route while authority is missing or archived', async () => {
    const missing = snapshot()
    missing.selected = {
      state: 'missing',
      comments: [],
      labels: [],
      links: [],
      recurrences: [],
      history: [],
    }
    const route = {
      kind: 'kata' as const,
      issueUID: '01J00000000000000000000001',
      graph: false,
      filters: { status: [], owner: [], label: [], relationship: [] },
    }
    const view = render(AppShell, {
      props: {
        route,
        snapshot: missing,
        loading: false,
        ...mutationProps(),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    expect(
      within(view.container).getByRole('status', { name: 'Selected issue status' }).textContent,
    ).toContain('unavailable from the current authority')

    const archived = snapshot()
    archived.selected = {
      state: 'archived',
      comments: [],
      labels: [],
      links: [],
      recurrences: [],
      history: [],
    }
    await view.rerender({ snapshot: archived })

    expect(
      within(view.container).getByRole('status', { name: 'Selected issue status' }).textContent,
    ).toContain('archived')
  })

  test('honors issue-scoped allowed actions without exposing project-wide controls', async () => {
    const onCreateIssue = vi.fn(async () => {})
    const scoped = snapshot()
    scoped.capabilities.scope = {
      kind: 'issue_subtree',
      project_uid: '01J00000000000000000000002',
      root_issue_uid: '01J00000000000000000000001',
    }
    scoped.capabilities.allowed_actions = [
      'issue.read',
      'issue.create_child',
      'issue.edit',
      'issue.metadata',
      'issue.close',
      'issue.reopen',
    ]
    scoped.selected = {
      state: 'available',
      issue: { ...scoped.collection[0]!, body: 'Scoped body', revision: 3, recurrence_id: 1 },
      comments: [],
      labels: [],
      links: [],
      recurrences: [
        {
          id: 1,
          uid: 'recurrence-1',
          project_id: 7,
          rrule: 'FREQ=WEEKLY',
          dtstart: '2026-06-01',
          timezone: 'UTC',
          template_title: 'Weekly example',
          template_body: '',
          template_labels: [],
          template_metadata: {},
          author: 'user-a',
          revision: 1,
          created_at: '2026-06-01T12:00:00Z',
          updated_at: '2026-06-01T12:00:00Z',
        },
      ],
      history: [],
    }

    render(AppShell, {
      props: {
        route: {
          kind: 'kata',
          issueUID: '01J00000000000000000000001',
          graph: false,
          filters: { status: [], owner: [], label: [], relationship: [] },
        },
        snapshot: scoped,
        loading: false,
        ...mutationProps({ onCreateIssue }),
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })

    expect(
      screen.getByRole('button', { name: 'New task' }).getAttribute('aria-disabled'),
    ).toBeNull()
    expect(
      screen
        .getByRole('button', {
          name: 'New project',
          description: 'This credential cannot create projects.',
        })
        .getAttribute('aria-disabled'),
    ).toBe('true')
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Edit title' }).disabled).toBe(
      false,
    )

    expect(screen.getByRole('region', { name: 'Checklist' })).not.toBeNull()
    expect(
      within(screen.getByRole('region', { name: 'Task detail' })).getByText('example-project'),
    ).toBeTruthy()
    expect(screen.queryByRole('button', { name: /^Project:/ })).toBeNull()
    expect(screen.queryByText('Repeats')).toBeNull()

    await fireEvent.click(screen.getByRole('button', { name: 'New task' }))
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Scoped child task' },
    })
    await fireEvent.keyDown(screen.getByRole('textbox', { name: 'Quick capture' }), {
      key: 'Enter',
    })
    expect(onCreateIssue).toHaveBeenCalledWith(
      'Scoped child task',
      {
        projectID: 7,
        projectUID: '01J00000000000000000000002',
        issueUID: '01J00000000000000000000001',
      },
      undefined,
      undefined,
    )
  })
})

function mutationProps(overrides: Record<string, unknown> = {}) {
  return {
    canMutate: true,
    mutationPending: false,
    mutationMessage: undefined,
    draftResetGeneration: 0,
    ownerOptions: [],
    searchReferences: vi.fn(async () => []),
    onMoveIssue: vi.fn(async () => true),
    onPatchMetadata: vi.fn(async () => true),
    onAddComment: vi.fn(async () => true),
    onEditIssue: vi.fn(async () => true),
    onAssignOwner: vi.fn(async () => true),
    onUnassignOwner: vi.fn(async () => true),
    onSetPriority: vi.fn(async () => true),
    onAddLabel: vi.fn(async () => true),
    onRemoveLabel: vi.fn(),
    onCloseIssue: vi.fn(async () => true),
    onReopenIssue: vi.fn(),
    onShowAround: vi.fn(async () => {}),
    onImportGitHub: vi.fn(async () => {}),
    onCreateIssue: vi.fn(async () => {}),
    onCreateRecurrence: vi.fn(async () => {}),
    onPatchRecurrence: vi.fn(async () => {}),
    onDeleteRecurrence: vi.fn(async () => {}),
    ...overrides,
  }
}

function snapshot(): UISnapshot {
  return {
    contract_version: '2',
    cursor: 12,
    capabilities: { writable: true, updates: 'sse', actor_policy: 'identity' },
    origin: 'https://daemon.example',
    origin_stable: true,
    catalog: [
      {
        project: {
          active: true,
          id: 7,
          uid: '01J00000000000000000000002',
          name: 'example-project',
          metadata: { area: 'Personal' },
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
        content_revision: 0,
        author: 'user-a',
        labels: [],
        created_at: '2026-08-01T09:00:00.000Z',
        updated_at: '2026-08-01T12:00:00.000Z',
      },
    ],
    collection_links: [],
  }
}

function accessProps(
  onAccessMutation: (
    draft: unknown,
    mutate: (context: MutationContext) => Promise<MutationResult>,
  ) => Promise<boolean>,
) {
  const current = snapshot()
  current.capabilities.token_audit_read = true
  current.capabilities.access_admin = true
  return {
    route: settingsRoute('access'),
    snapshot: current,
    loading: false,
    ...mutationProps(),
    onAccessMutation,
    onNavigate: vi.fn(),
    onCreateProject: vi.fn(async () => ({ changed: true })),
  }
}

function inboxRoute(): AppRoute {
  return {
    kind: 'kata',
    view: 'inbox',
    graph: false,
    filters: { status: [], owner: [], label: [], relationship: [] },
  }
}

function settingsRoute(section?: SettingsSection) {
  return {
    kind: 'kata' as const,
    view: 'settings' as const,
    ...(section ? { section } : {}),
    graph: false,
    filters: { status: [], owner: [], label: [], relationship: [] },
  }
}

function credentialsRoute() {
  return {
    kind: 'kata' as const,
    view: 'settings' as const,
    section: 'access' as const,
    graph: false,
    filters: { status: [], owner: [], label: [], relationship: [] },
  }
}

function isTeamsList(input: RequestInfo | URL): boolean {
  return new URL(requestURL(input)).pathname === '/api/v1/teams'
}

function policyResponse(visibility: 'all' | 'teams', teamUIDs: string[], revision: number) {
  return Response.json({
    policy: {
      project_uid: '01J00000000000000000000002',
      visibility,
      team_uids: teamUIDs,
      revision,
    },
  })
}

function teamRow(name: string): HTMLElement | null {
  return screen.queryByText(name, { selector: '.team-name' })
}

async function openTeam(name: string): Promise<void> {
  const row = await screen.findByText(name, { selector: '.team-name' })
  await fireEvent.click(row)
  // The team counts as open once its own row offers Delete.
  await screen.findByRole('button', { name: `Delete ${name}` })
}

function teamDetails(name: string): HTMLElement {
  return screen.getByText(name, { selector: '.team-name' }).closest('details')!
}

async function createTeamNamed(name: string): Promise<void> {
  await fireEvent.click(screen.getByRole('button', { name: 'New team' }))
  const field = screen.getByLabelText<HTMLInputElement>('New team name')
  await fireEvent.input(field, { target: { value: name } })
  await fireEvent.submit(field.form!)
}

function visibilitySelect(): HTMLButtonElement {
  return screen.getByRole<HTMLButtonElement>('combobox', { name: /^Visibility:/ })
}

async function chooseVisibility(label: 'Everyone' | 'Selected teams'): Promise<void> {
  await fireEvent.click(visibilitySelect())
  await fireEvent.click(screen.getByRole('option', { name: label }))
}

async function executeAccessMutation(
  _draft: unknown,
  mutate: (context: MutationContext) => Promise<MutationResult>,
): Promise<boolean> {
  const response = await mutate({ headers: new Headers(), body: (value) => value })
  return response.status === 200
}

describe('AppShell task selection', () => {
  afterEach(() => {
    cleanup()
  })

  const listRoute = {
    kind: 'kata' as const,
    view: 'all-open' as const,
    graph: false,
    filters: { status: [], owner: [], label: [], relationship: [] },
  }
  const firstUID = '01J00000000000000000000001'
  const secondUID = '01J00000000000000000000003'

  function shownTitle(): string | null {
    return within(screen.getByRole('region', { name: 'Task detail' })).getByRole('heading', {
      level: 2,
    }).textContent
  }

  function twoTaskSnapshot(): UISnapshot {
    const current = snapshot()
    current.collection = [
      ...current.collection,
      {
        ...current.collection[0]!,
        id: 2,
        uid: secondUID,
        short_id: 'a2',
        qualified_id: 'example-project#a2',
        title: 'Second issue',
        body: 'Second body',
      },
    ]
    current.selected = {
      state: 'available',
      issue: { ...current.collection[0]!, body: 'First body' },
      comments: [
        {
          id: 1,
          uid: '01J00000000000000000000004',
          issue_id: 1,
          author: 'user-a',
          body: 'First comment',
          created_at: '2026-08-01T12:00:00.000Z',
        },
      ],
      labels: [],
      links: [],
      recurrences: [],
      history: [],
    }
    return current
  }

  test.each([
    {
      name: 'a remote selected daemon',
      daemons: [
        {
          id: 'team-hub',
          url: 'https://daemon.example',
          default: false,
          local: false,
          auth: 'token',
          health: 'connected',
        },
      ] as WebDaemonInfo[],
      activeDaemonID: 'team-hub',
      command:
        'kata --daemon=team-hub docbank attachments get example-project#a1 01ATTACHMENT00000000000001',
    },
    {
      name: 'a local selected daemon',
      daemons: [
        {
          id: 'local',
          url: '',
          default: true,
          local: true,
          auth: 'none',
          health: 'connected',
        },
      ] as WebDaemonInfo[],
      activeDaemonID: 'local',
      command: 'kata docbank attachments get example-project#a1 01ATTACHMENT00000000000001',
    },
  ])(
    'names $name in large attachment download commands',
    ({ daemons, activeDaemonID, command }) => {
      const current = snapshot()
      current.capabilities.attachments = true
      current.selected = {
        state: 'available',
        issue: {
          ...current.collection[0]!,
          metadata: {
            'attachment.01ATTACHMENT00000000000001': {
              name: 'large.zip',
              media_type: 'application/zip',
              size: 101 << 20,
              docbank_version: 'v1',
            },
          },
        },
        comments: [],
        labels: [],
        links: [],
        recurrences: [],
        history: [],
      }
      render(AppShell, {
        props: {
          route: { ...listRoute, issueUID: firstUID },
          snapshot: current,
          loading: false,
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
          daemons,
          activeDaemonID,
        },
      })
      expect(
        screen.getByRole('button', {
          name: `Copy download command for large.zip: ${command}`,
        }),
      ).toBeTruthy()
    },
  )

  test('shows a clicked task in the same frame, before its snapshot arrives', async () => {
    const onNavigate = vi.fn<(route: AppRoute) => void>()
    const props = {
      route: { ...listRoute, issueUID: firstUID },
      snapshot: twoTaskSnapshot(),
      loading: false,
      ...mutationProps(),
      onNavigate,
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const { rerender } = render(AppShell, { props })
    expect(shownTitle()).toContain('Example issue')

    await fireEvent.click(screen.getByRole('button', { name: /Second issue/ }))
    expect(onNavigate).toHaveBeenLastCalledWith({ ...listRoute, issueUID: secondUID })
    // App keeps the accepted route and snapshot until the new snapshot lands.
    await rerender({ ...props, loading: true, requestedRoute: onNavigate.mock.lastCall![0] })

    expect(shownTitle()).toContain('Second issue')
    expect(await screen.findAllByText('Second body')).not.toHaveLength(0)
    expect(screen.queryAllByText('First comment')).toHaveLength(0)
    expect(screen.queryByText('No comments.')).toBeNull()
    expect(screen.queryByText('No events')).toBeNull()
    expect(screen.getByRole('status', { name: 'Loading comments' })).not.toBeNull()
    expect(screen.getByRole('button', { name: 'Edit title' })).toHaveProperty('disabled', true)

    const arrived = twoTaskSnapshot()
    arrived.selected = {
      ...arrived.selected!,
      issue: { ...arrived.collection[1]!, body: 'Second body' },
      comments: [{ ...arrived.selected!.comments[0]!, body: 'Second comment' }],
    }
    await rerender({
      ...props,
      route: { ...listRoute, issueUID: secondUID },
      snapshot: arrived,
      requestedRoute: undefined,
    })
    expect(await screen.findAllByText('Second comment')).not.toHaveLength(0)
    expect(screen.queryByRole('status', { name: 'Loading comments' })).toBeNull()
  })

  test('keeps an unsaved description while another task is open and after authority renews', async () => {
    const props = {
      route: { ...listRoute, issueUID: firstUID },
      snapshot: twoTaskSnapshot(),
      loading: false,
      draftFenceGeneration: 0,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const { rerender } = render(AppShell, { props })
    const openSecond = async () => {
      const arrived = twoTaskSnapshot()
      arrived.selected = {
        ...arrived.selected!,
        issue: { ...arrived.collection[1]!, body: 'Second body' },
      }
      await rerender({ ...props, route: { ...listRoute, issueUID: secondUID }, snapshot: arrived })
    }
    const description = () =>
      screen.queryByRole<HTMLTextAreaElement>('textbox', { name: 'Edit description' })

    await fireEvent.click(screen.getByRole('button', { name: 'Edit description' }))
    await fireEvent.input(screen.getByLabelText('Edit description'), {
      target: { value: 'Half typed' },
    })
    await openSecond()
    expect(description()).toBeNull()
    await rerender(props)
    expect(description()?.value).toBe('Half typed')

    await openSecond()
    // App advances the stored draft epoch before passing the new fence to the shell.
    new TaskDrafts().renewed()
    await rerender({ draftFenceGeneration: 1 })
    await rerender({ ...props, draftFenceGeneration: 1 })
    expect(description()?.value).toBe('Half typed')
  })

  test.each([
    { account: 'ada', login: 'second', kept: 'Half typed' },
    { account: 'grace', login: 'first', kept: undefined },
    { account: undefined, login: 'first', kept: 'Half typed' },
    { account: undefined, login: 'second', kept: undefined },
    // A remote daemon reports its configured token's account, not who signed in here.
    { account: 'ada', login: 'second', remote: true, kept: undefined },
    { account: 'ada', login: 'first', remote: true, kept: 'Half typed' },
    { account: 'grace', login: 'first', remote: true, kept: undefined },
    // A shared token reports no account, so its drafts outlast the login.
    { account: undefined, login: 'second', authKind: 'static_token', kept: 'Half typed' },
  ])(
    'offers a stored description to account $account under the $login login (remote $remote, $authKind): $kept',
    async ({ account, login, remote, authKind, kept }) => {
      const props = (owner: string | undefined) => {
        const current = twoTaskSnapshot()
        current.capabilities = {
          ...current.capabilities,
          ...(owner && { account: owner }),
          ...(authKind && { auth_kind: authKind }),
        }
        return {
          route: { ...listRoute, issueUID: firstUID },
          snapshot: current,
          loading: false,
          ...(remote && {
            daemons: [{ id: 'hub', local: false } as WebDaemonInfo],
            activeDaemonID: 'hub',
          }),
          ...mutationProps(),
          onNavigate: vi.fn(),
          onCreateProject: vi.fn(async () => ({ changed: true })),
        }
      }
      sessionStorage.setItem('kata.web.login-id.v1', 'first')
      const first = render(AppShell, { props: props(account && 'ada') })
      await fireEvent.click(screen.getByRole('button', { name: 'Edit description' }))
      await fireEvent.input(screen.getByLabelText('Edit description'), {
        target: { value: 'Half typed' },
      })
      first.unmount()
      sessionStorage.setItem('kata.web.login-id.v1', login)
      render(AppShell, { props: props(account) })
      expect(
        screen.queryByRole<HTMLTextAreaElement>('textbox', { name: 'Edit description' })?.value,
      ).toBe(kept)
    },
  )

  test('keeps a description draft to the installation that stored it', async () => {
    const props = {
      route: { ...listRoute, issueUID: firstUID },
      snapshot: twoTaskSnapshot(),
      loading: false,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const description = () =>
      screen.queryByRole<HTMLTextAreaElement>('textbox', { name: 'Edit description' })
    const openAt = (path: string) => {
      cleanup()
      mount.path = path
      render(AppShell, { props })
    }

    openAt('/one/')
    await fireEvent.click(screen.getByRole('button', { name: 'Edit description' }))
    await fireEvent.input(screen.getByLabelText('Edit description'), {
      target: { value: 'Half typed' },
    })
    openAt('/two/')
    expect(description()).toBeNull()
    openAt('/one/')
    expect(description()?.value).toBe('Half typed')
    mount.path = '/kata'
  })

  test('shows a refused board edit once inside the task drawer', async () => {
    const onDismissMutationMessage = vi.fn()
    render(AppShell, {
      props: {
        route: { ...listRoute, board: true, issueUID: firstUID },
        snapshot: twoTaskSnapshot(),
        loading: false,
        ...mutationProps(),
        mutationMessage: 'Priority refused',
        onDismissMutationMessage,
        onNavigate: vi.fn(),
        onCreateProject: vi.fn(async () => ({ changed: true })),
      },
    })
    const drawer = screen.getByRole('dialog', { name: 'Issue detail' })
    expect(drawer.contains(screen.getByText('Priority refused'))).toBe(true)
    await fireEvent.click(within(drawer).getByRole('button', { name: 'Dismiss' }))
    expect(onDismissMutationMessage).toHaveBeenCalledTimes(1)
  })

  test('keeps a half-typed comment when the open task moves from the board to the list', async () => {
    const props = {
      route: { ...listRoute, board: true as const, issueUID: firstUID },
      snapshot: twoTaskSnapshot(),
      loading: false,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const { rerender } = render(AppShell, { props })
    await fireEvent.input(screen.getByLabelText('Comment'), {
      target: { value: 'Half typed comment' },
    })
    await rerender({ ...props, route: { ...listRoute, issueUID: firstUID } })
    expect(screen.getByLabelText<HTMLTextAreaElement>('Comment').value).toBe('Half typed comment')
  })

  test('keeps the accepted task when the clicked task is not in the loaded list', async () => {
    const props = {
      route: { ...listRoute, issueUID: firstUID },
      snapshot: twoTaskSnapshot(),
      loading: true,
      ...mutationProps(),
      onNavigate: vi.fn(),
      onCreateProject: vi.fn(async () => ({ changed: true })),
    }
    const { rerender } = render(AppShell, { props })
    await rerender({
      ...props,
      requestedRoute: { ...listRoute, issueUID: '01J00000000000000000000009' },
    })
    expect(shownTitle()).toContain('Example issue')
    expect(await screen.findAllByText('First comment')).not.toHaveLength(0)
  })

  test.each(['authority loss', 'arrival', 'another selection', 'different route'] as const)(
    'handles a pending completion request after %s',
    async (change) => {
      const onNavigate = vi.fn<(route: AppRoute) => void>()
      const props = {
        route: { ...listRoute, issueUID: firstUID },
        snapshot: twoTaskSnapshot(),
        loading: false,
        ...mutationProps(),
        onNavigate,
        onCreateProject: vi.fn(async () => ({ changed: true })),
      }
      const { rerender } = render(AppShell, { props })
      await fireEvent.click(screen.getByRole('button', { name: 'Complete a2' }))
      await rerender({ loading: true, requestedRoute: onNavigate.mock.lastCall![0] })
      if (change === 'authority loss') await rerender({ canMutate: false })
      if (change === 'another selection') {
        await fireEvent.click(screen.getByRole('button', { name: /Example issue/ }))
        await rerender({ loading: false, requestedRoute: undefined })
        expect(screen.queryByRole('dialog', { name: 'Complete task' })).toBeNull()
      }
      if (change === 'different route')
        await rerender({ requestedRoute: { ...listRoute, issueUID: firstUID } })
      const arrived = twoTaskSnapshot()
      arrived.selected = {
        ...arrived.selected!,
        issue: { ...arrived.collection[1]!, body: 'Second body' },
      }
      await rerender({
        route: { ...listRoute, issueUID: secondUID },
        snapshot: arrived,
        loading: false,
        requestedRoute: undefined,
        canMutate: true,
      })
      const dialog = screen.queryByRole('dialog', { name: 'Complete task' })
      if (change === 'arrival') expect(dialog?.textContent).toContain('Second issue')
      else expect(dialog).toBeNull()
    },
  )
})
