import { FlashBanner } from '@kenn-io/kit-ui'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import type { ComponentProps } from 'svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'

import type { KataProjectSummary, KataTaskSearchFilters } from '../lib/kata/types'
import type { KataAreaSummary, KataCurrentView } from '../lib/kata/authority'
import Sidebar from './Sidebar.svelte'

const projects: KataProjectSummary[] = [
  project({
    id: 1,
    uid: 'project-inbox',
    name: 'Inbox',
    metadata: { role: 'inbox' },
    open_count: 2,
  }),
  project({
    id: 2,
    uid: 'project-example',
    name: 'example-project',
    metadata: { area: 'Personal' },
    open_count: 1,
  }),
  project({
    id: 3,
    uid: 'project-workspace',
    name: 'example-workspace',
    metadata: { area: 'Work' },
    open_count: 4,
  }),
]

const areas: KataAreaSummary[] = [
  { name: 'Personal', projects: [projects[1]!] },
  { name: 'Work', projects: [projects[2]!] },
]

const currentView: KataCurrentView = {
  name: 'today',
  fetched_at: '2026-05-16T10:00:00Z',
  groups: [{ id: 'today', title: 'Today', issues: [] }],
}

const allScopeFilters: KataTaskSearchFilters = {
  scope: { kind: 'all' },
  status: 'open',
  owner: '',
  label: '',
  query: '',
}

type SidebarProps = ComponentProps<typeof Sidebar>

function renderSidebar(overrides: Partial<SidebarProps> = {}) {
  return render(Sidebar, {
    props: {
      areas,
      currentView,
      searchFilters: allScopeFilters,
      projectCreationBlockedReason: undefined,
      onOpenView: vi.fn(),
      onOpenProject: vi.fn(),
      onCreateProject: vi.fn(),
      ...overrides,
    },
  })
}

describe('Sidebar', () => {
  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('renders system views, expanded area groups, and project creation in order', () => {
    renderSidebar()

    const navigation = screen.getByRole('region', { name: 'Kata navigation' })
    const systemViewLabels = [
      'Inbox',
      'Needs attention',
      'Scheduled',
      'Delegated',
      'All open',
      'Logbook',
    ]
    const systemViewButtons = systemViewLabels.map((name) =>
      within(navigation).getByRole('button', { name }),
    )
    expect(within(navigation).queryByRole('button', { name: /^Today\b/ })).toBeNull()
    for (const button of within(navigation).getAllByRole('button')) {
      expect(button.classList).not.toContain('active')
    }
    expect(within(navigation).queryByRole('button', { name: 'Upcoming' })).toBeNull()
    expect(within(navigation).queryByRole('button', { name: /^Deadlines?$/ })).toBeNull()
    const personal = within(navigation).getByRole('button', { name: /^Personal\s+1$/ })
    const work = within(navigation).getByRole('button', { name: /^Work\s+1$/ })
    const create = within(navigation).getByRole('button', { name: 'New project' })

    expect(personal.getAttribute('aria-expanded')).toBe('true')
    expect(work.getAttribute('aria-expanded')).toBe('true')
    const ordered = [...systemViewButtons, personal, work, create]
    for (let index = 0; index < ordered.length - 1; index += 1) {
      expect(ordered[index]!.compareDocumentPosition(ordered[index + 1]!)).toBe(
        Node.DOCUMENT_POSITION_FOLLOWING,
      )
    }
  })

  it('counts the visible Inbox aggregate rather than project totals', () => {
    renderSidebar({
      currentView: {
        name: 'inbox',
        groups: [
          {
            id: 'inbox',
            title: 'Inbox',
            issues: [{ uid: 'issue-a' }, { uid: 'issue-b' }, { uid: 'issue-c' }] as never,
          },
        ],
      },
    })

    expect(screen.getByRole('button', { name: 'Inbox 3' })).not.toBeNull()
  })

  it('counts issues needing attention while that view is open', async () => {
    const onOpenView = vi.fn()
    renderSidebar({
      onOpenView,
      currentView: {
        name: 'attention',
        groups: [
          { id: 'attention-stuck', title: 'Stuck', issues: [{ uid: 'a' }] as never },
          {
            id: 'attention-request',
            title: 'Requests',
            issues: [{ uid: 'b' }, { uid: 'c' }] as never,
          },
        ],
      },
    })

    const button = screen.getByRole('button', { name: 'Needs attention 3' })
    expect(button.classList).toContain('active')
    await fireEvent.click(button)
    expect(onOpenView).toHaveBeenCalledWith('attention')
  })

  it('has no Inbox project selector', () => {
    renderSidebar()

    expect(screen.queryByRole('button', { name: /^Inbox project:/ })).toBeNull()
    expect(screen.queryByText(/Inbox project/)).toBeNull()
  })

  it('keeps a system view highlighted while it is narrowed to a project', () => {
    renderSidebar({
      currentView: { name: 'scheduled', groups: [] },
      searchFilters: {
        ...allScopeFilters,
        scope: { kind: 'project', project_uid: 'project-example' },
      },
    })

    expect(screen.getByRole('button', { name: 'Scheduled' }).classList.contains('active')).toBe(
      true,
    )
    expect(
      screen.getByRole('button', { name: /^example-project\b/ }).classList.contains('active'),
    ).toBe(false)
  })

  it('highlights a project row only for plain project browsing', () => {
    renderSidebar({
      currentView: { name: 'all', groups: [] },
      searchFilters: {
        ...allScopeFilters,
        scope: { kind: 'project', project_uid: 'project-example' },
      },
    })

    expect(
      screen.getByRole('button', { name: /^example-project\b/ }).classList.contains('active'),
    ).toBe(true)
    expect(screen.getByRole('button', { name: 'Inbox' }).classList.contains('active')).toBe(false)
    expect(screen.getByRole('button', { name: 'All open' }).classList.contains('active')).toBe(
      false,
    )
  })

  it('opens Settings from its one footer entry and clears the current view highlight', async () => {
    const onOpenSettings = vi.fn()
    renderSidebar({
      currentView: { name: 'all', groups: [] },
      settingsActive: true,
      onOpenSettings,
    })
    const footer = screen.getByRole('navigation', { name: 'Settings' })
    expect(
      within(footer)
        .getAllByRole('button')
        .map((button) => button.textContent?.trim()),
    ).toEqual(['Settings'])
    expect(screen.getByRole('button', { name: 'All open' }).classList).not.toContain('active')
    await fireEvent.click(screen.getByRole('button', { name: 'Settings' }))
    expect(onOpenSettings).toHaveBeenCalledOnce()
  })

  it('keeps area collapse state while mounted and resets it after remount', async () => {
    const view = renderSidebar()
    const personal = screen.getByRole('button', { name: /^Personal\s+1$/ })

    await fireEvent.click(personal)
    expect(personal.getAttribute('aria-expanded')).toBe('false')
    expect(screen.queryByRole('button', { name: /^example-project\b/ })).toBeNull()

    await view.rerender({ areas: [...areas] })
    expect(
      screen.getByRole('button', { name: /^Personal\s+1$/ }).getAttribute('aria-expanded'),
    ).toBe('false')

    view.unmount()
    renderSidebar()
    expect(
      screen.getByRole('button', { name: /^Personal\s+1$/ }).getAttribute('aria-expanded'),
    ).toBe('true')
  })

  it('opens system views and project scopes from the restored sidebar', async () => {
    const onOpenView = vi.fn()
    const onOpenProject = vi.fn()

    renderSidebar({ onOpenView, onOpenProject })

    await fireEvent.click(screen.getByRole('button', { name: 'Inbox' }))
    expect(onOpenView).toHaveBeenCalledWith('inbox')

    await fireEvent.click(screen.getByRole('button', { name: 'Delegated' }))
    expect(onOpenView).toHaveBeenCalledWith('delegated')

    await fireEvent.click(screen.getByRole('button', { name: 'Logbook' }))
    expect(onOpenView).toHaveBeenCalledWith('logbook')

    await fireEvent.click(screen.getByRole('button', { name: /^example-project\b/ }))
    expect(onOpenProject).toHaveBeenCalledWith('project-example')
  })

  it('keeps project rows navigation-only without rename affordances', async () => {
    const onOpenProject = vi.fn()
    renderSidebar({
      onOpenProject,
      currentView: { name: 'all', groups: [] },
      searchFilters: {
        ...allScopeFilters,
        scope: { kind: 'project', project_uid: 'project-example' },
      },
    })

    const projectButton = screen.getByRole('button', { name: /^example-project\b/ })
    expect(projectButton.classList.contains('active')).toBe(true)
    expect(screen.queryByRole('button', { name: 'Rename example-project' })).toBeNull()
    expect(screen.queryByRole('textbox', { name: 'Rename project' })).toBeNull()

    await fireEvent.click(projectButton)
    await fireEvent.doubleClick(projectButton)
    expect(screen.queryByRole('textbox', { name: 'Rename project' })).toBeNull()
    expect(onOpenProject).toHaveBeenCalledWith('project-example')
  })

  it('keeps a refused project draft for retry and leaves navigation to the caller', async () => {
    render(FlashBanner)
    const onCreateProject = vi
      .fn(async () => ({ changed: true }))
      .mockRejectedValueOnce(new Error('Project creation refused'))
    const onOpenProject = vi.fn()

    renderSidebar({ onCreateProject, onOpenProject })

    await fireEvent.click(screen.getByRole('button', { name: 'New project' }))
    const input = screen.getByRole('textbox', { name: 'New project name' })
    await waitFor(() => expect(input).toBe(document.activeElement))
    await fireEvent.input(input, { target: { value: 'New Project' } })
    await fireEvent.submit(input.closest('form')!)

    expect(await screen.findByText('Project creation refused')).not.toBeNull()
    expect((input as HTMLInputElement).value).toBe('New Project')
    await fireEvent.submit(input.closest('form')!)
    await waitFor(() => {
      expect(onCreateProject).toHaveBeenCalledWith('New Project')
      expect(onCreateProject).toHaveBeenCalledTimes(2)
    })
    expect(onOpenProject).not.toHaveBeenCalled()
    expect(screen.queryByRole('textbox', { name: 'New project name' })).toBeNull()
  })

  it('blocks project creation while mutation authority is disabled', async () => {
    const onCreateProject = vi.fn(async () => ({ changed: true }))
    const reason = 'Example blocked reason.'
    const view = renderSidebar({ onCreateProject, projectCreationBlockedReason: reason })

    const create = screen.getByRole('button', { name: 'New project', description: reason })
    expect(create.getAttribute('aria-disabled')).toBe('true')
    create.focus()
    expect((await screen.findByRole('tooltip')).textContent?.trim()).toBe(reason)
    await fireEvent.click(create)
    expect(screen.queryByRole('textbox', { name: 'New project name' })).toBeNull()

    await view.rerender({ projectCreationBlockedReason: undefined })
    await fireEvent.click(screen.getByRole('button', { name: 'New project' }))
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'New project name' })
    await fireEvent.input(input, { target: { value: 'Blocked Project' } })

    await view.rerender({ projectCreationBlockedReason: reason })
    expect(input.disabled).toBe(true)
    await fireEvent.submit(input.closest('form')!)
    expect(onCreateProject).not.toHaveBeenCalled()
  })

  it('dismisses an empty new-project draft on blur', async () => {
    renderSidebar()
    await fireEvent.click(screen.getByRole('button', { name: 'New project' }))
    const input = screen.getByRole('textbox', { name: 'New project name' })
    await waitFor(() => expect(input).toBe(document.activeElement))
    input.blur()
    await waitFor(() =>
      expect(screen.queryByRole('textbox', { name: 'New project name' })).toBeNull(),
    )
    await waitFor(() =>
      expect(screen.getByRole('button', { name: 'New project' })).toBe(document.activeElement),
    )
  })

  it('returns focus to New project when escape cancels an empty draft', async () => {
    renderSidebar()
    await fireEvent.click(screen.getByRole('button', { name: 'New project' }))
    const input = screen.getByRole('textbox', { name: 'New project name' })
    await waitFor(() => expect(input).toBe(document.activeElement))
    await fireEvent.keyDown(input, { key: 'Escape' })
    await waitFor(() =>
      expect(screen.queryByRole('textbox', { name: 'New project name' })).toBeNull(),
    )
    await waitFor(() =>
      expect(screen.getByRole('button', { name: 'New project' })).toBe(document.activeElement),
    )
  })

  it('places the name field before create in tab order', async () => {
    renderSidebar()
    await fireEvent.click(screen.getByRole('button', { name: 'New project' }))
    const input = screen.getByRole('textbox', { name: 'New project name' })
    const create = screen.getByRole('button', {
      name: 'Create new project',
      description: 'Enter a project name first.',
    })
    expect(input.compareDocumentPosition(create)).toBe(Node.DOCUMENT_POSITION_FOLLOWING)
    expect(create.getAttribute('aria-disabled')).toBe('true')
  })

  it('does not create a project from an empty draft', async () => {
    const onCreateProject = vi.fn(async () => ({ changed: true }))
    renderSidebar({ onCreateProject })
    await fireEvent.click(screen.getByRole('button', { name: 'New project' }))
    await fireEvent.click(
      screen.getByRole('button', {
        name: 'Create new project',
        description: 'Enter a project name first.',
      }),
    )
    expect(onCreateProject).not.toHaveBeenCalled()
  })

  it('returns focus to New project after a successful create', async () => {
    const onCreateProject = vi.fn(async () => ({ changed: true }))
    renderSidebar({ onCreateProject })
    await fireEvent.click(screen.getByRole('button', { name: 'New project' }))
    const input = screen.getByRole('textbox', { name: 'New project name' })
    await fireEvent.input(input, { target: { value: 'Created Project' } })
    await fireEvent.submit(input.closest('form')!)
    await waitFor(() => expect(onCreateProject).toHaveBeenCalledWith('Created Project'))
    await waitFor(() =>
      expect(screen.getByRole('button', { name: 'New project' })).toBe(document.activeElement),
    )
  })

  it('cancels the draft with Escape from the create button', async () => {
    renderSidebar()
    await fireEvent.click(screen.getByRole('button', { name: 'New project' }))
    const input = screen.getByRole('textbox', { name: 'New project name' })
    await waitFor(() => expect(input).toBe(document.activeElement))
    const create = screen.getByRole('button', { name: 'Create new project' })
    create.focus()
    await fireEvent.keyDown(create, { key: 'Escape' })
    await waitFor(() =>
      expect(screen.getByRole('button', { name: 'New project' })).toBe(document.activeElement),
    )
  })

  it('keeps a non-empty new-project draft visible on blur', async () => {
    renderSidebar()
    await fireEvent.click(screen.getByRole('button', { name: 'New project' }))
    const input = screen.getByRole('textbox', { name: 'New project name' })
    await fireEvent.input(input, { target: { value: 'draft-name' } })
    input.blur()
    await waitFor(() => expect(document.activeElement).not.toBe(input))
    expect(screen.getByRole('textbox', { name: 'New project name' })).not.toBeNull()
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'New project name' }).value).toBe(
      'draft-name',
    )
  })

  it('offers Add repository under New project only when linking is available', async () => {
    const view = renderSidebar()
    expect(screen.queryByRole('button', { name: 'Add repository' })).toBeNull()

    const onAddRepository = vi.fn()
    await view.rerender({ onAddRepository })
    const create = screen.getByRole('button', { name: 'New project' })
    const add = screen.getByRole('button', { name: 'Add repository' })
    expect(create.compareDocumentPosition(add)).toBe(Node.DOCUMENT_POSITION_FOLLOWING)
    await fireEvent.click(add)
    expect(onAddRepository).toHaveBeenCalledOnce()
  })

  it('discards its local draft when shared project creation ends', async () => {
    const view = renderSidebar({ creatingProject: true })
    await fireEvent.input(screen.getByRole('textbox', { name: 'New project name' }), {
      target: { value: 'cancelled-project' },
    })
    await view.rerender({ creatingProject: false })
    await fireEvent.click(screen.getByRole('button', { name: 'New project' }))
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'New project name' }).value).toBe(
      '',
    )
  })

  it('resets a project draft after authentication authority changes', async () => {
    const view = renderSidebar({ draftFenceGeneration: 0 })
    await fireEvent.click(screen.getByRole('button', { name: 'New project' }))
    await fireEvent.input(screen.getByRole('textbox', { name: 'New project name' }), {
      target: { value: 'Old authority project' },
    })

    await view.rerender({ draftFenceGeneration: 1 })

    expect(screen.queryByRole('textbox', { name: 'New project name' })).toBeNull()
  })
})

function project(overrides: Partial<KataProjectSummary>): KataProjectSummary {
  return {
    id: 1,
    uid: 'project',
    name: 'Project',
    metadata: {},
    open_count: 0,
    ...overrides,
  }
}
