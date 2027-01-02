import {
  cleanup,
  fireEvent,
  render as renderComponent,
  screen,
  waitFor,
  within,
} from '@testing-library/svelte'
import type { ComponentProps } from 'svelte'
import { createRawSnippet, tick } from 'svelte'
import { fromStore, writable } from 'svelte/store'
import { afterEach, describe, expect, it, vi } from 'vitest'

import type { KataTaskSummary } from '../lib/kata/types'
import type { KataCurrentView } from '../lib/kata/authority'
import IssueCollection from './IssueCollection.svelte'
import {
  KATA_TASK_COLUMNS_STORAGE_KEY,
  loadKataTaskColumnVisibility,
  loadKataTaskColumnWidths,
} from '../lib/kata/columns'

interface IssueListRenderOptions {
  props: {
    currentView: KataCurrentView
    issueCatalog?: readonly KataTaskSummary[] | undefined
    [key: string]: unknown
  }
}

function render(_component: typeof IssueCollection, options: IssueListRenderOptions) {
  const issueCatalog =
    options.props.issueCatalog ?? options.props.currentView.groups.flatMap((group) => group.issues)
  return renderComponent(IssueCollection, {
    props: { now: Date.now(), ...options.props, issueCatalog } as ComponentProps<
      typeof IssueCollection
    >,
  })
}

const baseIssues: KataTaskSummary[] = [
  task({
    id: 101,
    uid: 'issue-pay-rent',
    project_id: 2,
    project_uid: 'project-example',
    short_id: 'pay-rent',
    qualified_id: 'example-project#pay-rent',
    title: 'Review example project',
    project_name: 'example-project',
    owner: 'user-a',
    priority: 0,
    labels: ['home', 'monthly'],
    updated_at: '2026-05-14T08:00:00Z',
    metadata: { deadline_on: '2026-05-15' },
  }),
  task({
    id: 102,
    uid: 'issue-review-example',
    project_id: 3,
    project_uid: 'project-workspace',
    short_id: 'review-example',
    qualified_id: 'example-workspace#review-example',
    title: 'Prepare summary',
    project_name: 'example-workspace',
    owner: 'user-a',
    priority: 3,
    updated_at: '2026-05-16T08:00:00Z',
    metadata: { scheduled_on: '2026-05-16' },
  }),
]

const currentView: KataCurrentView = {
  name: 'today',
  fetched_at: '2026-05-16T10:00:00Z',
  groups: [
    {
      id: 'overdue',
      title: 'Overdue',
      issues: [baseIssues[0]!],
    },
    {
      id: 'today',
      title: 'Today',
      issues: [baseIssues[1]!],
    },
  ],
}

const delegatedIssue = task({
  ...baseIssues[0]!,
  metadata: { ...baseIssues[0]!.metadata, teammate: 'user-b' },
})
const delegatedView: KataCurrentView = {
  name: 'delegated',
  fetched_at: '2026-05-16T10:00:00Z',
  groups: [
    {
      id: 'user-a/user-b',
      title: 'user-b for user-a',
      handoff: { teammate: 'user-b', author: 'user-a' },
      issues: [delegatedIssue],
    },
  ],
}

describe('IssueCollection', () => {
  afterEach(() => {
    cleanup()
    window.localStorage.clear()
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
    vi.unstubAllEnvs()
    vi.useRealTimers()
  })

  it('counts tasks in a project heading only when the list is complete', async () => {
    const view = render(IssueCollection, {
      props: { currentView: viewWithIssues(baseIssues), partial: true, onSelect: vi.fn() },
    })
    const heading = screen.getByRole('heading', { name: 'All Open' })
    expect(within(heading).queryByText('2')).toBeNull()
    await view.rerender({ partial: false })
    expect(within(heading).getByText('2')).toBeTruthy()
  })

  it('defers a new sort until the rest of the tasks arrive', async () => {
    const newest = { ...baseIssues[1]!, title: 'Zebra' }
    const view = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([newest, baseIssues[0]!]),
        partial: true,
        loading: true,
        onSelect: vi.fn(),
      },
    })
    await fireEvent.click(screen.getByRole('button', { name: /Sort by Title/ }))
    expect(visibleRows()[0]?.textContent).toContain('Zebra')
    await view.rerender({ partial: false, loading: false })
    expect(visibleRows()[0]?.textContent).toContain(baseIssues[0]!.title)
  })

  it('keeps the focused newest row when more projects arrive', async () => {
    const first = { id: 'workspace', title: 'Workspace', issues: [baseIssues[1]!] }
    const second = { id: 'example', title: 'Example', issues: [baseIssues[0]!] }
    const view = render(IssueCollection, {
      props: {
        currentView: { ...viewWithIssues([]), groups: [first] },
        partial: true,
        loading: true,
        openProjects: 2,
        onSelect: vi.fn(),
      },
    })
    expect(screen.getByText('Loading…')).toBeTruthy()
    expect(screen.queryByText('Workspace')).toBeNull()
    expect(screen.queryByText('1 task')).toBeNull()
    const row = visibleRows()[0]!
    row.focus()
    await view.rerender({
      currentView: { ...viewWithIssues([]), groups: [first, second] },
      issueCatalog: baseIssues,
      partial: false,
      loading: false,
    })
    expect(screen.getByText('2 tasks')).toBeTruthy()
    expect(visibleRows()[0]).toBe(row)
    expect(document.activeElement).toBe(row)
  })

  it('keeps the lead mounted when switching between empty and populated views', async () => {
    const lead = createRawSnippet(() => ({ render: () => '<input aria-label="First task" />' }))
    const empty = createRawSnippet(() => ({ render: () => '<p>Empty workspace</p>' }))
    const view = render(IssueCollection, { props: { currentView, lead, empty, onSelect: vi.fn() } })
    const input = screen.getByRole('textbox', { name: 'First task' })
    expect(screen.getByText('Empty workspace')).toBeTruthy()
    await view.rerender({ empty: undefined })
    expect(screen.getByRole('textbox', { name: 'First task' })).toBe(input)
    expect(screen.getByText('Review example project')).toBeTruthy()
  })

  describe('capped render', () => {
    function manyTasks(count: number): KataTaskSummary[] {
      return Array.from({ length: count }, (_, index) =>
        task({
          id: 1000 + index,
          uid: `bulk-${String(index).padStart(5, '0')}`,
          short_id: `b${index}`,
          qualified_id: `example-project#b${index}`,
          title: `Bulk ${String(index).padStart(5, '0')}`,
        }),
      )
    }
    function renderMany(count: number, extra: Record<string, unknown> = {}) {
      const issues = manyTasks(count)
      return render(IssueCollection, {
        props: {
          currentView: {
            name: 'today',
            fetched_at: '2026-05-16T10:00:00Z',
            groups: [{ id: 'all', title: 'All', issues }],
          },
          scopedProjectName: 'example-project',
          onSelect: vi.fn(),
          ...extra,
        },
      })
    }

    it('renders a prefix of a long list and still reports the full count', () => {
      renderMany(1000, { scopedProjectName: null })
      expect(visibleRows()).toHaveLength(75)
      expect(screen.getByText('1000 tasks')).toBeTruthy()
    })

    it.each(['ArrowDown', 'j'])(
      'renders the next chunk when %s runs past the last rendered row',
      async (key) => {
        const issues = manyTasks(1000)
        const props = {
          currentView: viewWithIssues(issues),
          issueCatalog: issues,
          onSelect: vi.fn(),
        }
        const { rerender } = render(IssueCollection, { props })
        const last = visibleRows()[74]!
        last.focus()
        await fireEvent.keyDown(last, { key })
        await waitFor(() => expect(visibleRows()).toHaveLength(150))
        await waitFor(() => expect(document.activeElement).toBe(visibleRows()[75]))

        await rerender({ ...props, resultsKey: 'pinned', selectedIssueUID: 'bulk-00160' })
        expect(visibleRows()).toHaveLength(161)
        const pinned = visibleRows()[160]!
        pinned.focus()
        await fireEvent.keyDown(pinned, { key })
        await waitFor(() => expect(visibleRows()).toHaveLength(236))
        await waitFor(() =>
          expect((document.activeElement as HTMLElement).dataset.uid).toBe('bulk-00161'),
        )
      },
    )

    it('renders every row when End is pressed and focuses the last one', async () => {
      // Cross multiple 75-row chunks without making DOM construction dominate this keyboard test.
      const { container } = renderMany(301)
      const first = container.querySelector<HTMLElement>('button.row')!
      first.focus()
      await fireEvent.keyDown(first, { key: 'End' })
      await waitFor(() => expect(container.querySelectorAll('button.row')).toHaveLength(301))
      await waitFor(() =>
        expect((document.activeElement as HTMLElement | null)?.dataset.uid).toBe('bulk-00300'),
      )
    })

    it('keeps full group counts and reveals later headings as the prefix grows', async () => {
      window.localStorage.setItem(
        'kata:issue-sort/v1',
        JSON.stringify({ key: 'title', direction: 'asc' }),
      )
      const issues = manyTasks(1000)
      const { container } = render(IssueCollection, {
        props: {
          currentView: {
            ...viewWithIssues(issues),
            groups: [
              { id: 'first', title: 'First group', issues: issues.slice(0, 100) },
              { id: 'second', title: 'Second group', issues: issues.slice(100) },
            ],
          },
          onSelect: vi.fn(),
        },
      })
      expect(visibleRows()).toHaveLength(75)
      expect(container.querySelector('.group-count')?.textContent).toBe('100')
      expect(screen.queryByText('Second group')).toBeNull()
      await fireEvent.keyDown(visibleRows()[74]!, { key: 'ArrowDown' })
      expect(visibleRows()).toHaveLength(150)
      expect(screen.getByText('Second group')).toBeTruthy()
      expect(
        Array.from(container.querySelectorAll('.group-count'), (node) => node.textContent),
      ).toEqual(['100', '900'])
      expect(visibleRows()[149]?.dataset.uid).toBe('bulk-00149')
    })

    it('grows once when the sentinel intersects and re-arms the observer', async () => {
      let observations = 0
      const disconnect = vi.fn()
      vi.stubGlobal(
        'IntersectionObserver',
        class {
          constructor(
            private callback: IntersectionObserverCallback,
            options: IntersectionObserverInit,
          ) {
            expect(options.root).toBeInstanceOf(HTMLDivElement)
            expect(options.rootMargin).toBe('1500px 0px')
          }
          observe(target: Element) {
            expect(target.classList.contains('row-sentinel')).toBe(true)
            if (observations++ === 0)
              this.callback(
                [{ isIntersecting: true } as IntersectionObserverEntry],
                this as unknown as IntersectionObserver,
              )
          }
          disconnect = disconnect
        },
      )
      try {
        renderMany(1000)
        await waitFor(() => expect(visibleRows()).toHaveLength(150))
        expect(observations).toBe(2)
        expect(disconnect).toHaveBeenCalled()
      } finally {
        vi.unstubAllGlobals()
      }
    })

    it('keeps growth on selection', async () => {
      // Row limits and focus do not depend on optional metadata columns.
      window.localStorage.setItem(KATA_TASK_COLUMNS_STORAGE_KEY, JSON.stringify([]))
      // Keep one extra row beyond the selection so its position alone cannot preserve the count.
      const issues = manyTasks(77)
      const props = {
        currentView: viewWithIssues(issues),
        issueCatalog: issues,
        onSelect: vi.fn(),
        navigationGeneration: 0,
        resultsKey: 'all',
      }
      const { container, rerender } = render(IssueCollection, { props })
      await fireEvent.keyDown(container.querySelectorAll('button.row')[74]!, { key: 'ArrowDown' })
      await waitFor(() => expect(visibleRows()).toHaveLength(77))
      await rerender({ ...props, navigationGeneration: 1, selectedIssueUID: 'bulk-00075' })
      expect(visibleRows()).toHaveLength(77)
      expect(container.querySelector('button.row.selected')?.getAttribute('data-uid')).toBe(
        'bulk-00075',
      )
    })

    it('resets changed results in the first render', async () => {
      // Row limits do not depend on optional metadata columns.
      window.localStorage.setItem(KATA_TASK_COLUMNS_STORAGE_KEY, JSON.stringify([]))
      // One row beyond the reset's 75-row cap detects a transient over-render.
      const issues = manyTasks(276)
      const props = {
        currentView: viewWithIssues(issues),
        issueCatalog: issues,
        onSelect: vi.fn(),
        resultsKey: 'all',
      }
      const { container, rerender } = render(IssueCollection, { props })
      await fireEvent.keyDown(visibleRows()[74]!, { key: 'ArrowDown' })
      expect(visibleRows()).toHaveLength(150)

      const addedRows: string[] = []
      const observer = new MutationObserver((records) => {
        for (const record of records) {
          for (const node of record.addedNodes) {
            if (!(node instanceof HTMLElement)) continue
            const rows = node.matches('button.row')
              ? [node]
              : node.querySelectorAll<HTMLElement>('button.row')
            for (const row of rows) addedRows.push(row.dataset.uid!)
          }
        }
      })
      observer.observe(container, { childList: true, subtree: true })
      try {
        await rerender({
          ...props,
          resultsKey: 'search',
          currentView: viewWithIssues(issues.slice(200)),
        })
        expect(visibleRows()).toHaveLength(75)
        expect(visibleRows()[74]?.dataset.uid).toBe('bulk-00274')
        expect(addedRows).toContain('bulk-00274')
        expect(addedRows.every((uid) => Number(uid.slice(5)) < 275)).toBe(true)
      } finally {
        observer.disconnect()
      }

      await fireEvent.keyDown(visibleRows()[0]!, { key: 'End' })
      expect(visibleRows()).toHaveLength(76)
      expect(document.activeElement).toBe(visibleRows()[75])
      expect((document.activeElement as HTMLElement).dataset.uid).toBe('bulk-00275')
    })

    it('resets growth when the results key changes with the same tasks', async () => {
      const issues = manyTasks(76)
      const props = {
        currentView: viewWithIssues(issues),
        issueCatalog: issues,
        onSelect: vi.fn(),
        resultsKey: 'all',
      }
      const { rerender } = render(IssueCollection, { props })
      await fireEvent.keyDown(visibleRows()[0]!, { key: 'End' })
      expect(visibleRows()).toHaveLength(76)
      expect(document.activeElement).toBe(visibleRows()[75])
      expect((document.activeElement as HTMLElement).dataset.uid).toBe('bulk-00075')

      await rerender({ ...props, resultsKey: 'same-results-new-key' })
      expect(visibleRows()).toHaveLength(75)
    })

    it.each([
      { target: 'row', index: 40, leadingCount: 80 },
      { target: 'graph button', index: 5, leadingCount: 160 },
    ])(
      'retains $target focus when a refresh adds $leadingCount earlier roots',
      async ({ target, index, leadingCount }) => {
        window.localStorage.setItem(
          'kata:issue-sort/v1',
          JSON.stringify({ key: 'title', direction: 'asc' }),
        )
        const issues = manyTasks(400)
        const props = {
          currentView: viewWithIssues(issues),
          issueCatalog: issues,
          selectedIssueUID: issues[0]!.uid,
          onSelect: vi.fn(),
          onOpenGraph: vi.fn(),
        }
        const { container, rerender } = render(IssueCollection, { props })
        const focused = container.querySelectorAll<HTMLButtonElement>(
          target === 'row' ? 'button.row' : '.graph-action',
        )[index]!
        focused.focus()
        expect(document.activeElement).toBe(focused)
        const leading = manyTasks(leadingCount).map((issue, leadingIndex) => ({
          ...issue,
          uid: `leading-${leadingIndex}`,
          short_id: `leading-${leadingIndex}`,
          title: `Ahead ${leadingIndex}`,
        }))
        const refreshed = [...leading, ...issues]
        await rerender({
          ...props,
          currentView: viewWithIssues(refreshed),
          issueCatalog: refreshed,
        })

        expect(document.activeElement).toBe(focused)
        if (target === 'row') {
          expect(container.querySelector('button.row[data-uid="bulk-00040"]')).toBe(focused)
          await fireEvent.keyDown(focused, { key: 'ArrowDown' })
          expect((document.activeElement as HTMLElement).dataset.uid).toBe('bulk-00041')
        }
      },
    )

    it('retains row focus without a selection when a refresh moves it past the cap', async () => {
      window.localStorage.setItem(
        'kata:issue-sort/v1',
        JSON.stringify({ key: 'title', direction: 'asc' }),
      )
      const issues = manyTasks(400)
      const snapshots = writable(issues)
      const snapshot = fromStore(snapshots)
      // Update snapshot props alone; rerender also invalidates the unchanged selection prop.
      const { container } = renderComponent(IssueCollection, {
        props: {
          now: Date.now(),
          get currentView() {
            return viewWithIssues(snapshot.current)
          },
          get issueCatalog() {
            return snapshot.current
          },
          selectedIssueUID: null,
          onSelect: vi.fn(),
        },
      })
      const focused = visibleRows()[40]!
      focused.focus()
      expect(document.activeElement).toBe(focused)
      const leading = manyTasks(80).map((issue, index) => ({
        ...issue,
        uid: `leading-${index}`,
        short_id: `leading-${index}`,
        title: `Ahead ${index}`,
      }))
      snapshots.set([...leading, ...issues])
      await tick()

      expect(container.querySelector('button.row[data-uid="bulk-00040"]')).toBe(focused)
      expect(document.activeElement).toBe(focused)
      await fireEvent.keyDown(focused, { key: 'ArrowDown' })
      expect((document.activeElement as HTMLElement).dataset.uid).toBe('bulk-00041')
    })

    it('keeps a selected child and its scroll anchor when its root moves past the cap', async () => {
      window.localStorage.setItem(
        'kata:issue-sort/v1',
        JSON.stringify({ key: 'title', direction: 'asc' }),
      )
      const issues = manyTasks(400)
      const root = issues[80]!
      const child = task({
        uid: 'selected-child',
        short_id: 'child',
        title: 'Selected child',
        parent: {
          uid: root.uid,
          short_id: root.short_id,
        },
        parent_short_id: root.short_id,
      })
      const catalog = [...issues, child]
      const props = {
        currentView: viewWithIssues(catalog),
        issueCatalog: catalog,
        selectedIssueUID: child.uid,
        onSelect: vi.fn(),
      }
      const { container, rerender } = render(IssueCollection, { props })
      await fireEvent.click(visibleRows()[80]!.querySelector('.chevron')!)
      const childRow = container.querySelector<HTMLElement>('button.row.selected')!
      expect(childRow.dataset.uid).toBe(child.uid)
      const body = container.querySelector<HTMLDivElement>('.table-body')!
      body.scrollTop = 2400
      vi.spyOn(body, 'getBoundingClientRect').mockReturnValue({ top: 0, bottom: 600 } as DOMRect)
      const rootRow = visibleRows()[80]!
      vi.spyOn(childRow, 'getBoundingClientRect').mockImplementation(() => {
        const top = rootRow.textContent?.includes('ZZ last root') ? 9700 : 100
        return { top, bottom: top + 30 } as DOMRect
      })
      const moved = catalog.map((issue) =>
        issue.uid === root.uid ? { ...issue, title: 'ZZ last root' } : issue,
      )
      await rerender({ ...props, currentView: viewWithIssues(moved), issueCatalog: moved })

      expect(container.querySelector('button.row.selected')).toBe(childRow)
      await waitFor(() => expect(body.scrollTop).toBe(12000))
    })

    it.each([
      { action: 'clearing the selection', selectedIssueUID: null },
      { action: 'selecting an earlier row', selectedIssueUID: 'bulk-00005' },
    ])('keeps the deep-linked prefix after $action', async ({ selectedIssueUID }) => {
      window.localStorage.setItem(
        'kata:issue-sort/v1',
        JSON.stringify({ key: 'title', direction: 'asc' }),
      )
      const issues = manyTasks(400)
      const props = {
        currentView: viewWithIssues(issues),
        issueCatalog: issues,
        selectedIssueUID: 'bulk-00300',
        onSelect: vi.fn(),
      }
      const { container, rerender } = render(IssueCollection, { props })
      expect(visibleRows()).toHaveLength(301)
      const lastRow = visibleRows()[300]!
      expect(lastRow.dataset.uid).toBe('bulk-00300')
      expect(container.contains(document.activeElement)).toBe(false)

      await rerender({ ...props, selectedIssueUID })

      expect(visibleRows()).toHaveLength(301)
      expect(visibleRows()[300]).toBe(lastRow)
    })

    it('renders the prefix that holds a selected issue beyond the cap', async () => {
      const { container } = renderMany(1000, { selectedIssueUID: 'bulk-00500' })
      await waitFor(() =>
        expect(container.querySelector('button.row.selected')?.getAttribute('data-uid')).toBe(
          'bulk-00500',
        ),
      )
      expect(visibleRows().length).toBeLessThan(1000)
    })
  })

  it('expands snapshot-bounded descendants without loading task detail', async () => {
    const parent = task({
      uid: 'issue-parent',
      short_id: 'parent',
      qualified_id: 'example-project#parent',
      title: 'Parent task',
      child_counts: { open: 1, total: 1 },
    })
    const child = task({
      uid: 'issue-child',
      short_id: 'child',
      qualified_id: 'example-project#child',
      title: 'Child task',
      parent_short_id: parent.short_id,
      child_counts: { open: 1, total: 1 },
    })
    const grandchild = task({
      uid: 'issue-grandchild',
      short_id: 'grandchild',
      qualified_id: 'example-project#grandchild',
      title: 'Grandchild task',
      parent_short_id: child.short_id,
    })

    render(IssueCollection, {
      props: {
        currentView: viewWithIssues([parent]),
        issueCatalog: [parent, child, grandchild],
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    const parentRow = screen.getByRole('button', { name: /Parent task/ })
    await fireEvent.keyDown(parentRow, { key: 'ArrowRight' })
    const childRow = await screen.findByRole('button', { name: /Child task/ })
    await fireEvent.keyDown(childRow, { key: 'ArrowRight' })

    expect(await screen.findByRole('button', { name: /Grandchild task/ })).toBeTruthy()
  })

  it('renders the heading, table columns, and the selected row metadata', () => {
    render(IssueCollection, {
      props: {
        currentView,
        selectedIssueUID: 'issue-pay-rent',
        loading: false,
        onSelect: () => {},
      },
    })

    expect(screen.getByRole('heading', { name: 'Today' })).toBeTruthy()
    expect(screen.getByRole('button', { name: /Sort by Priority/ })).toBeTruthy()
    expect(screen.queryByRole('button', { name: /Sort by Updated/ })).toBeNull()
    expect(screen.getByRole('button', { name: /Sort by Title/ })).toBeTruthy()

    const row = screen.getByRole('button', {
      name: (name) =>
        name.includes('Review example project') &&
        name.includes('example-project#pay-rent') &&
        name.includes('project: example-project') &&
        name.includes('owner: user-a') &&
        name.includes('priority: 0') &&
        name.includes('home') &&
        name.includes('monthly'),
    })
    expect(row.getAttribute('aria-current')).toBe('true')
    expect(row.classList.contains('selected')).toBe(true)
    expect(within(row).getByText('Review example project')).toBeTruthy()
    expect(within(row).getByText('P0')).toBeTruthy()
    expect(within(row).getByText('home')).toBeTruthy()
    expect(within(row).getByText('monthly')).toBeTruthy()
    expect(within(row).getByText('user-a')).toBeTruthy()
  })

  it('keeps Project available to screen readers without resizing beside the detail pane', () => {
    const { container } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([baseIssues[0]!]),
        selectedIssueUID: null,
        loading: false,
        detailBeside: true,
        onSelect: () => {},
      },
    })

    expect(container.querySelector('.cell-project')).toBeTruthy()
    expect(container.querySelector('.cell-project .kit-sr-only')?.textContent).toBe(
      'example-project',
    )
    expect(screen.queryByRole('separator', { name: 'Resize Project column' })).toBeNull()
  })

  it('copies the short task ID with C on the focused row', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText } })
    render(IssueCollection, {
      props: {
        currentView: viewWithIssues([baseIssues[0]!]),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })
    const row = screen.getByRole('button', { name: /Review example project/ })
    row.focus()

    await fireEvent.keyDown(row, { key: 'c' })

    expect(writeText).toHaveBeenCalledWith('pay-rent')
    expect(row.getAttribute('aria-keyshortcuts')).toBe('c')
  })

  it.each([
    ['no recorded reason', { status: 'closed', closed_at: '2026-05-15T12:00:00Z' }, /^May 15$/],
    [
      'local closing date',
      { status: 'closed', closed_reason: 'done', closed_at: '2026-05-15T04:00:00Z' },
      /May 14/,
    ],
    ['open task', { status: 'open' }, /^$/],
  ] as const)('shows the Closed cell for %s in Logbook', (_name, fields, expected) => {
    vi.stubEnv('TZ', 'America/Los_Angeles')
    const issue = task(fields)
    const { container } = render(IssueCollection, {
      props: {
        currentView: {
          name: 'logbook',
          fetched_at: '2026-05-16T10:00:00Z',
          groups: [{ id: 'results', title: 'Results', issues: [issue] }],
        },
        now: new Date('2026-05-16T12:00:00Z').getTime(),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })
    expect(container.querySelector('.cell-closed')?.textContent?.trim()).toMatch(expected)
  })

  it('marks a past due date in the Due column', () => {
    const { container } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([baseIssues[0]!]),
        now: new Date('2026-05-16T12:00:00Z').getTime(),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })
    expect(container.querySelector('.cell-due')?.classList.contains('cell-date--overdue')).toBe(
      true,
    )
  })

  const resizeLogbookView: KataCurrentView = {
    name: 'logbook',
    fetched_at: '2026-05-16T10:00:00Z',
    groups: [
      {
        id: '2026-05-14',
        title: 'May 14',
        issues: [
          task({
            ...baseIssues[0]!,
            status: 'closed',
            closed_at: new Date(2026, 4, 14, 12).toISOString(),
          }),
        ],
      },
    ],
  }
  const resizeCases: [string, KataCurrentView][] = [
    ['Date', currentView],
    ['Closed', resizeLogbookView],
    ['Due', viewWithIssues([baseIssues[0]!])],
  ]

  it.each(resizeCases)('resizes the %s column with the keyboard', async (label, currentView) => {
    render(IssueCollection, {
      props: {
        currentView,
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })
    const handle = screen.getByRole('separator', { name: `Resize ${label} column` })
    const before = Number(handle.getAttribute('aria-valuenow'))
    await fireEvent.keyDown(handle, { key: 'ArrowRight' })
    expect(Number(handle.getAttribute('aria-valuenow'))).toBe(before + 8)
  })

  it.each([
    ['date', currentView, /Overdue/, /Today 1/],
    ['handoff', delegatedView, /user-b for user-a/, undefined],
  ] as const)(
    'keeps %s group headings when filtering by project',
    (_kind, currentView, first, second) => {
      render(IssueCollection, {
        props: {
          currentView,
          scopedProjectName: 'example-project',
          selectedIssueUID: null,
          loading: false,
          onSelect: () => {},
        },
      })
      expect(screen.getByRole('heading', { name: first, level: 3 })).toBeTruthy()
      if (second) expect(screen.getByRole('heading', { name: second, level: 3 })).toBeTruthy()
    },
  )

  it('applies Due sorting from the column heading', async () => {
    const overdue = task({
      uid: 'overdue',
      updated_at: '2026-05-14T08:00:00Z',
      metadata: { deadline_on: '2026-05-10' },
    })
    const later = task({
      uid: 'later',
      updated_at: '2026-05-15T08:00:00Z',
      metadata: { deadline_on: '2026-05-20' },
    })
    render(IssueCollection, {
      props: {
        currentView: viewWithIssues([overdue, later]),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    const dueSort = screen.getByRole('button', { name: /Sort by Due/ })
    await fireEvent.click(dueSort)

    expect(dueSort.getAttribute('aria-pressed')).toBe('true')
    expect(visibleRows().map((row) => row.dataset.uid)).toEqual(['overdue', 'later'])
  })

  it('orders parents and expanded children by their earliest deadline', async () => {
    const parent = task({
      uid: 'parent',
      short_id: 'parent',
      title: 'Parent',
      deadline_on_date: '2026-05-30',
      child_counts: { open: 2, total: 2 },
    })
    const late = task({
      uid: 'late',
      title: 'Late child',
      parent_short_id: 'parent',
      deadline_on_date: '2026-05-25',
    })
    const early = task({
      uid: 'early',
      title: 'Early child',
      parent_short_id: 'parent',
      deadline_on_date: '2026-05-01',
    })
    const middle = task({ uid: 'middle', title: 'Middle', deadline_on_date: '2026-05-20' })
    render(IssueCollection, {
      props: {
        currentView: viewWithIssues([middle, parent, late, early]),
        issueCatalog: [middle, parent, late, early],
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })
    await fireEvent.click(screen.getByRole('button', { name: /Sort by Due/ }))
    expect(visibleRows().map((row) => row.dataset.uid)).toEqual(['parent', 'middle'])
    await fireEvent.keyDown(screen.getByRole('button', { name: /Parent/ }), { key: 'ArrowRight' })
    expect(visibleRows().map((row) => row.dataset.uid)).toEqual([
      'parent',
      'early',
      'late',
      'middle',
    ])
  })

  it('sorts Scheduled groups by Date and restores the sort', async () => {
    const early = task({ uid: 'early', title: 'Z early', scheduled_on_date: '2026-05-01' })
    const late = task({
      uid: 'late',
      title: 'A late',
      deadline_on_date: '2026-05-20',
      scheduled_on_date: '2026-04-01',
    })
    const earlySecond = task({
      uid: 'early-second',
      title: 'Z early',
      deadline_on_date: '2026-05-02',
    })
    const lateSecond = task({ uid: 'late-second', title: 'A late', deadline_on_date: '2026-05-21' })
    const view: KataCurrentView = {
      name: 'scheduled',
      fetched_at: '2026-05-16T10:00:00Z',
      groups: [
        { id: 'first', title: 'First', issues: [late, early] },
        { id: 'second', title: 'Second', issues: [lateSecond, earlySecond] },
      ],
    }
    const props = { currentView: view, selectedIssueUID: null, loading: false, onSelect: () => {} }
    render(IssueCollection, { props })
    expect(visibleRows().map((row) => row.dataset.uid)).toEqual([
      'late',
      'early',
      'late-second',
      'early-second',
    ])
    await fireEvent.click(screen.getByRole('button', { name: /Sort by Date/ }))
    expect(visibleRows().map((row) => row.dataset.uid)).toEqual([
      'early',
      'late',
      'early-second',
      'late-second',
    ])
    expect(screen.getByRole('heading', { name: /First/ })).toBeTruthy()
    expect(screen.getByRole('heading', { name: /Second/ })).toBeTruthy()
    cleanup()
    render(IssueCollection, { props })
    expect(visibleRows().map((row) => row.dataset.uid)).toEqual([
      'early',
      'late',
      'early-second',
      'late-second',
    ])
  })

  it.each(['today', 'scheduled'] as const)(
    'restores %s Date sorting after Due is hidden in All open',
    async (name) => {
      const early = task({ uid: 'early', title: 'Z early', deadline_on_date: '2026-05-01' })
      const late = task({ uid: 'late', title: 'A late', deadline_on_date: '2026-05-20' })
      const issues = [late, early]
      const all = render(IssueCollection, {
        props: { currentView: viewWithIssues(issues), onSelect: () => {} },
      })
      await fireEvent.click(screen.getByRole('button', { name: 'Display' }))
      await fireEvent.click(screen.getByRole('checkbox', { name: 'Due' }))
      all.unmount()

      const props = {
        currentView: { name, groups: [{ id: 'group', title: 'Group', issues }] },
        onSelect: () => {},
      }
      const first = render(IssueCollection, { props })
      await fireEvent.click(screen.getByRole('button', { name: 'Sort by Date' }))
      expect(visibleRows().map((row) => row.dataset.uid)).toEqual(['early', 'late'])
      first.unmount()
      render(IssueCollection, { props })

      expect(screen.getByRole('button', { name: 'Sort by Date, currently ascending' })).toBeTruthy()
      expect(visibleRows().map((row) => row.dataset.uid)).toEqual(['early', 'late'])
      expect(JSON.parse(localStorage.getItem('kata:issue-sort/v1')!)).toEqual({
        key: 'due',
        direction: 'asc',
      })
    },
  )

  it('keeps Inbox task rows without a group heading', () => {
    const { container } = render(IssueCollection, {
      props: {
        currentView: {
          name: 'inbox',
          fetched_at: '2026-05-16T10:00:00Z',
          groups: [{ id: 'inbox', title: 'Inbox', issues: [baseIssues[0]!] }],
        },
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })
    expect(container.querySelector('.group-title')).toBeNull()
  })

  it('renders the projected deadline date in the due column and accessible text', async () => {
    const issue = task({
      title: 'Timed deadline',
      metadata: { deadline_on: '2026-09-01T00:30:00Z' },
      deadline_on_date: '2026-08-31',
    })
    const { container, rerender } = render(IssueCollection, {
      props: {
        now: new Date(2026, 11, 31).getTime(),
        currentView: viewWithIssues([issue]),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    expect(container.querySelector('.cell-due')?.textContent?.trim()).toBe('Aug 31')
    expect(screen.getByRole('button', { name: /Due Aug 31/ })).toBeTruthy()

    await rerender({ now: new Date(2027, 0, 1).getTime() })
    expect(container.querySelector('.cell-due')?.textContent?.trim()).toBe("Aug 31 '26")
    expect(screen.getByRole('button', { name: /Due Aug 31 '26/ })).toBeTruthy()
  })

  it('shows needs-review once, as the Review badge, not also as a label', () => {
    const review = task({
      uid: 'issue-review',
      title: 'Review me',
      labels: ['needs-review', 'docs'],
    })
    const { container } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([review]),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    expect(container.querySelector('.attention-badge')?.textContent?.trim()).toBe('Review')
    const tags = [...container.querySelectorAll('.cell-tags .kit-chip, .cell-tags > *')].map(
      (tag) => tag.textContent?.trim(),
    )
    expect(tags).toContain('docs')
    expect(tags).not.toContain('needs-review')
  })

  it('shows a row whose two requests read the same', () => {
    const request = { from: 'example-agent', message: 'Please review' }
    const asked = task({
      uid: 'issue-asked',
      title: 'Asked twice',
      metadata: { 'notify.YWxpY2U': request, 'notify.YWxpY2Ug': request },
    })
    render(IssueCollection, {
      props: {
        currentView: viewWithIssues([asked]),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })
    expect(screen.getByRole('button', { name: /Asked twice/ })).toBeTruthy()
  })

  it('badges a row that needs attention and gives its reason', () => {
    const stuck = task({
      uid: 'issue-stuck',
      title: 'Stuck on credentials',
      metadata: { 'work.attention': 'stuck', 'work.attention_msg': 'CI token expired' },
    })
    const quiet = task({ uid: 'issue-quiet', title: 'Quiet task' })
    const { container } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([stuck, quiet]),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    const badges = container.querySelectorAll('.attention-badge')
    expect(badges).toHaveLength(1)
    expect(badges[0]!.textContent?.trim()).toBe('Stuck')
    expect(badges[0]!.getAttribute('title')).toBe('Stuck: CI token expired')
    expect(
      screen.getByRole('button', { name: /Stuck on credentials.*Stuck: CI token expired/ }),
    ).toBeTruthy()
  })

  it('keeps Needs attention grouped by urgency under the default sort', () => {
    const stuck = task({
      uid: 'issue-stuck',
      title: 'Stuck task',
      updated_at: '2026-05-01T08:00:00Z',
    })
    const asked = task({
      uid: 'issue-asked',
      title: 'Asked task',
      updated_at: '2026-05-15T08:00:00Z',
    })
    render(IssueCollection, {
      props: {
        currentView: {
          name: 'attention',
          fetched_at: '2026-05-16T10:00:00Z',
          groups: [
            { id: 'attention-stuck', title: 'Stuck', issues: [stuck] },
            { id: 'attention-request', title: 'Requests', issues: [asked] },
          ],
        },
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    expect(
      screen.getAllByRole('heading', { level: 3 }).map((heading) => heading.textContent?.trim()),
    ).toEqual(['Stuck 1', 'Requests 1'])
  })

  it('leaves the badge to the group heading in Needs attention, and keeps the reason for screen readers', () => {
    const stuck = task({
      uid: 'issue-stuck',
      title: 'Stuck task',
      metadata: { 'work.attention': 'stuck', 'work.attention_msg': 'CI token expired' },
    })
    const { container } = render(IssueCollection, {
      props: {
        currentView: {
          name: 'attention',
          fetched_at: '2026-05-16T10:00:00Z',
          groups: [{ id: 'attention-stuck', title: 'Stuck', issues: [stuck] }],
        },
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    expect(container.querySelector('.attention-badge')).toBeNull()
    expect(screen.getByRole('button', { name: /Stuck task.*Stuck: CI token expired/ })).toBeTruthy()
  })

  it('renders only authoritative ready rows even though other tasks are open', () => {
    const closed = task({
      ...baseIssues[1]!,
      id: 103,
      uid: 'issue-closed',
      short_id: 'closed',
      qualified_id: 'example-workspace#closed',
      title: 'Closed task',
      status: 'closed',
    })
    render(IssueCollection, {
      props: {
        currentView: {
          ...currentView,
          groups: [{ id: 'ready', title: 'Ready', issues: [...baseIssues, closed] }],
        },
        selectedIssueUID: null,
        loading: false,
        statusFilter: 'ready',
        readyIssueUIDs: new Set([baseIssues[0]!.uid]),
        onSelect: () => {},
      },
    })

    expect(screen.getByRole('button', { name: /Review example project/ })).toBeTruthy()
    expect(screen.queryByRole('button', { name: /Prepare summary/ })).toBeNull()
    expect(screen.queryByRole('button', { name: /Closed task/ })).toBeNull()
  })

  it('opens a graph from a row action without selecting the task', async () => {
    const onSelect = vi.fn()
    const onOpenGraph = vi.fn()
    render(IssueCollection, {
      props: {
        currentView: viewWithIssues(baseIssues),
        selectedIssueUID: null,
        loading: false,
        onSelect,
        onOpenGraph,
      },
    })

    const row = screen.getByRole('button', { name: /Review example project/ })
    const frame = row.parentElement
    expect(frame).toBeTruthy()
    await fireEvent.click(within(frame!).getByRole('button', { name: 'Open reachable graph' }))

    expect(onOpenGraph).toHaveBeenCalledWith(baseIssues[0])
    expect(onSelect).not.toHaveBeenCalled()
  })

  it('keeps snapshot loading out of the visual layout', () => {
    render(IssueCollection, {
      props: {
        currentView,
        selectedIssueUID: null,
        loading: true,
        onSelect: () => {},
      },
    })

    const loading = screen.getByText('Loading snapshot')
    expect(loading.classList.contains('kit-sr-only')).toBe(true)
    expect(screen.queryByText('Updating')).toBeNull()
  })

  it('keeps the header in the scrolling table with Project and Due before Updated', () => {
    const { container } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues(baseIssues),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    const tableBody = container.querySelector('.table-body')
    const tableHeader = container.querySelector('.table-header')
    expect(tableBody?.contains(tableHeader)).toBe(true)

    const labels = Array.from(tableHeader?.querySelectorAll('.col') ?? []).map((el) =>
      el.textContent?.trim(),
    )
    expect(labels.slice(0, 5)).toEqual(['Title', 'Project', 'Due', 'Updated', 'Priority'])
    const row = screen.getByRole('button', { name: /Review example project/ })
    expect(row.querySelector('.cell-id')).toBeNull()
    expect(row.querySelector('.cell-project')?.textContent).toContain('example-project')
  })

  it('keeps columns hidden and resized in another tab', async () => {
    const props = {
      currentView: viewWithIssues(baseIssues),
      selectedIssueUID: null,
      loading: false,
      onSelect: () => {},
    }
    const first = render(IssueCollection, { props })
    const second = render(IssueCollection, { props })
    async function changeColumn(container: HTMLElement, label: string) {
      const tab = within(container)
      const handle = tab.getByRole('separator', { name: `Resize ${label} column` })
      await fireEvent.keyDown(handle, { key: 'ArrowRight' })
      const width = Number(handle.getAttribute('aria-valuenow'))
      await fireEvent.click(tab.getByRole('button', { name: 'Display' }))
      await fireEvent.click(screen.getByRole('checkbox', { name: label }))
      return width
    }

    const due = await changeColumn(first.container, 'Due')
    first.unmount()
    const owner = await changeColumn(second.container, 'Owner')
    expect(loadKataTaskColumnVisibility()).toMatchObject({ due: false, owner: false })
    expect(loadKataTaskColumnWidths()).toMatchObject({ due, owner })
  })

  it('hides Labels while keeping Title and Project visible', async () => {
    const { container } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues(baseIssues),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    const header = container.querySelector<HTMLElement>('.table-header')!
    const row = screen.getByText('Review example project').closest('button')
    const table = container.querySelector<HTMLElement>('.table')
    expect(row).not.toBeNull()
    expect(table).not.toBeNull()
    expect(table!.style.getPropertyValue('--table-cols-wide')).toContain('minmax(96px, 200px)')

    await fireEvent.click(screen.getByRole('button', { name: 'Display' }))
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Labels' }))

    expect(within(header).getByText('Title')).toBeTruthy()
    expect(within(header).getByText('Project')).toBeTruthy()
    expect(within(header).queryByText('Labels')).toBeNull()
    expect(within(row!).queryByText('home')).toBeNull()
    expect(table!.style.getPropertyValue('--table-cols-wide')).not.toContain('minmax(96px, 200px)')
  })

  describe('Blocked by column', () => {
    const peer = (short_id: string) => ({
      uid: `uid-${short_id}`,
      short_id,
      qualified_id: `example-project#${short_id}`,
    })
    const blocked = task({
      ...baseIssues[0]!,
      uid: 'issue-blocked-row',
      short_id: 'blocked-row',
      qualified_id: 'example-project#blocked-row',
      title: 'Blocked row',
      blocked_by: [peer('x1'), peer('y2'), peer('z3'), peer('q4'), peer('r5')],
      open_blocked_by: [peer('a1'), peer('b2'), peer('c3'), peer('d4'), peer('e5')],
    })
    const view: KataCurrentView = {
      ...currentView,
      name: 'inbox',
      groups: [{ id: 'inbox', title: 'Inbox', issues: [blocked] }],
    }

    function enableColumn() {
      localStorage.setItem(
        KATA_TASK_COLUMNS_STORAGE_KEY,
        JSON.stringify(['project', 'due', 'updated', 'priority', 'owner', 'blockedBy', 'tags']),
      )
    }

    it('is hidden until turned on', () => {
      const { container } = render(IssueCollection, {
        props: { currentView: view, selectedIssueUID: null, loading: false, onSelect: () => {} },
      })
      expect(container.querySelector('.cell-blocked-by')).toBeNull()
    })

    it('shows short ids for same-project blockers in any view, with +N in its own element', () => {
      enableColumn()
      const { container } = render(IssueCollection, {
        props: { currentView: view, selectedIssueUID: null, loading: false, onSelect: () => {} },
      })

      const header = container.querySelector<HTMLElement>('.table-header')!
      expect(within(header).getByText('Blocked by')).toBeTruthy()
      const cell = container.querySelector<HTMLElement>('.cell-blocked-by')!
      expect(cell.querySelector('.blocked-ids')?.textContent?.trim()).toBe('a1, b2, c3')
      expect(cell.querySelector('.blocked-more')?.textContent?.trim()).toBe('+2')
      expect(cell.title).toBe(
        'example-project#a1, example-project#b2, example-project#c3, example-project#d4, example-project#e5',
      )
    })

    it('qualifies a blocker from another project', () => {
      enableColumn()
      const mixed = task({
        ...blocked,
        open_blocked_by: [
          peer('a1'),
          { uid: 'uid-z9', short_id: 'z9', qualified_id: 'other-project#z9' },
        ],
      })
      const { container } = render(IssueCollection, {
        props: {
          currentView: { ...view, groups: [{ id: 'inbox', title: 'Inbox', issues: [mixed] }] },
          selectedIssueUID: null,
          loading: false,
          onSelect: () => {},
        },
      })
      const cell = container.querySelector<HTMLElement>('.cell-blocked-by')!
      expect(cell.querySelector('.blocked-ids')?.textContent?.trim()).toBe('a1, other-project#z9')
      expect(cell.querySelector('.blocked-more')).toBeNull()
    })
  })

  it('restores hidden columns after remount', async () => {
    const first = render(IssueCollection, {
      props: {
        currentView: viewWithIssues(baseIssues),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Display' }))
    for (const name of ['Project', 'Due', 'Updated', 'Priority', 'Owner', 'Labels']) {
      await fireEvent.click(screen.getByRole('checkbox', { name }))
    }
    first.unmount()

    const second = render(IssueCollection, {
      props: {
        currentView: viewWithIssues(baseIssues),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    const header = second.container.querySelector<HTMLElement>('.table-header')!
    expect(within(header).queryByText('Project')).toBeNull()
    expect(within(header).queryByText('Due')).toBeNull()
    expect(within(header).queryByText('Updated')).toBeNull()
    expect(within(header).queryByText('Priority')).toBeNull()
    expect(within(header).queryByText('Owner')).toBeNull()
    expect(within(header).queryByText('Labels')).toBeNull()
  })

  it.each(['not-json', JSON.stringify({ key: 'future', direction: 'asc' })])(
    'uses the default sort for a bad saved value: %s',
    (saved) => {
      localStorage.setItem('kata:issue-sort/v1', saved)
      render(IssueCollection, {
        props: { currentView: viewWithIssues(baseIssues), onSelect: () => {} },
      })
      expect(
        screen.getByRole('button', { name: 'Sort by Updated, currently descending' }),
      ).toBeTruthy()
    },
  )

  it('reads the latest saved sort when the list is reopened', () => {
    const props = { currentView: viewWithIssues(baseIssues), onSelect: () => {} }
    const first = render(IssueCollection, { props })
    first.unmount()
    localStorage.setItem('kata:issue-sort/v1', JSON.stringify({ key: 'owner', direction: 'asc' }))
    render(IssueCollection, { props })
    expect(screen.getByRole('button', { name: 'Sort by Owner, currently ascending' })).toBeTruthy()
  })

  it('reconciles a restored sort whose optional column is disabled', () => {
    localStorage.setItem(
      KATA_TASK_COLUMNS_STORAGE_KEY,
      JSON.stringify(['updated', 'priority', 'due', 'tags']),
    )
    localStorage.setItem('kata:issue-sort/v1', JSON.stringify({ key: 'owner', direction: 'desc' }))

    render(IssueCollection, {
      props: {
        currentView,
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    expect(screen.queryByRole('button', { name: /Sort by Owner/ })).toBeNull()
    expect(
      screen
        .getByRole('button', { name: 'Sort by Title, currently ascending' })
        .getAttribute('aria-pressed'),
    ).toBe('true')
    expect(JSON.parse(localStorage.getItem('kata:issue-sort/v1')!)).toEqual({
      key: 'title',
      direction: 'asc',
    })
  })

  it('restores ID sorting when the ID column is hidden by default', async () => {
    localStorage.setItem('kata:issue-sort/v1', JSON.stringify({ key: 'id', direction: 'asc' }))

    render(IssueCollection, {
      props: { currentView: viewWithIssues(baseIssues), onSelect: () => {} },
    })

    expect(visibleRowTitles()).toEqual(['Review example project', 'Prepare summary'])
    expect(JSON.parse(localStorage.getItem('kata:issue-sort/v1')!)).toEqual({
      key: 'id',
      direction: 'asc',
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Display' }))
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Owner' }))
    expect(visibleRowTitles()).toEqual(['Review example project', 'Prepare summary'])
    await fireEvent.click(screen.getByRole('checkbox', { name: 'ID' }))
    expect(screen.getByRole('button', { name: 'Sort by ID, currently ascending' })).toBeTruthy()
    await fireEvent.click(screen.getByRole('checkbox', { name: 'ID' }))
    expect(JSON.parse(localStorage.getItem('kata:issue-sort/v1')!)).toEqual({
      key: 'title',
      direction: 'asc',
    })
  })

  it('keeps column toggles usable when localStorage writes fail', async () => {
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new Error('quota')
    })
    const { container } = render(IssueCollection, {
      props: {
        currentView,
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Display' }))
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Owner' }))

    expect(
      within(container.querySelector<HTMLElement>('.table-header')!).queryByText('Owner'),
    ).toBeNull()
  })

  it('resets an invisible active sort to Title ascending', async () => {
    render(IssueCollection, {
      props: {
        currentView,
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Sort by Priority' }))
    expect(
      screen
        .getByRole('button', { name: 'Sort by Priority, currently ascending' })
        .getAttribute('aria-pressed'),
    ).toBe('true')

    await fireEvent.click(screen.getByRole('button', { name: 'Display' }))
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Priority' }))

    expect(screen.queryByRole('button', { name: /Sort by Priority/ })).toBeNull()
    expect(
      screen
        .getByRole('button', { name: 'Sort by Title, currently ascending' })
        .getAttribute('aria-pressed'),
    ).toBe('true')
    expect(JSON.parse(localStorage.getItem('kata:issue-sort/v1')!)).toEqual({
      key: 'title',
      direction: 'asc',
    })
  })

  it('defaults flat lists to recently updated first', () => {
    render(IssueCollection, {
      props: {
        currentView: viewWithIssues(baseIssues),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    expect(visibleRowTitles()).toEqual(['Prepare summary', 'Review example project'])
  })

  it('clicking the Priority column header reorders rows by priority', async () => {
    render(IssueCollection, {
      props: {
        currentView: viewWithIssues(baseIssues),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    expect(visibleRowTitles()).toEqual(['Prepare summary', 'Review example project'])

    await fireEvent.click(screen.getByRole('button', { name: /Sort by Priority/ }))

    expect(visibleRowTitles()).toEqual(['Review example project', 'Prepare summary'])

    await fireEvent.click(screen.getByRole('button', { name: /Sort by Priority/ }))

    expect(visibleRowTitles()).toEqual(['Prepare summary', 'Review example project'])
  })

  it('clicking the Updated column header flips the default recency order', async () => {
    render(IssueCollection, {
      props: {
        currentView: viewWithIssues(baseIssues),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: /Sort by Updated/ }))

    expect(visibleRowTitles()).toEqual(['Review example project', 'Prepare summary'])
  })

  it('lists the last closed task first in Logbook under any saved sort', async () => {
    const zebra = task({
      uid: 'zebra-task',
      short_id: 'zebra-task',
      qualified_id: 'example-project#zebra-task',
      title: 'Zebra task',
      parent_short_id: 'apple-task',
      status: 'closed',
      closed_at: new Date(2026, 4, 16, 13).toISOString(),
      updated_at: new Date(2026, 4, 16, 13).toISOString(),
    })
    const apple = task({
      uid: 'apple-task',
      short_id: 'apple-task',
      qualified_id: 'example-project#apple-task',
      title: 'Apple task',
      status: 'closed',
      closed_at: new Date(2026, 4, 16, 12).toISOString(),
      updated_at: new Date(2026, 4, 16, 14).toISOString(),
    })
    const logbookView: KataCurrentView = {
      name: 'logbook',
      fetched_at: currentView.fetched_at,
      groups: [{ id: '2026-05-16', title: 'May 16', issues: [apple, zebra] }],
    }

    for (const savedSort of [null, JSON.stringify({ key: 'title', direction: 'asc' })]) {
      window.localStorage.clear()
      if (savedSort) window.localStorage.setItem('kata:issue-sort/v1', savedSort)
      const { unmount } = render(IssueCollection, {
        props: {
          currentView: logbookView,
          issueCatalog: [zebra, apple],
          selectedIssueUID: null,
          loading: false,
          onSelect: () => {},
        },
      })

      await fireEvent.keyDown(screen.getByRole('button', { name: /Apple task/ }), {
        key: 'ArrowRight',
      })
      expect(
        visibleRows().map((row) => row.querySelector('.title-text')?.textContent?.trim()),
      ).toEqual(['Zebra task', 'Apple task'])
      expect(screen.getByText('Sorted by Closed, newest first')).toBeTruthy()
      expect(screen.queryByRole('button', { name: /^Sort by/ })).toBeNull()
      unmount()
    }
  })

  it('keeps grouped headings when sorting inside visible groups', async () => {
    render(IssueCollection, {
      props: {
        currentView,
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: /Sort by Priority/ }))

    expect(screen.getByRole('heading', { level: 3, name: /^Overdue\s+1$/ })).toBeTruthy()
    expect(screen.getByRole('heading', { level: 3, name: /^Today\s+1$/ })).toBeTruthy()

    await fireEvent.click(
      screen.getByRole('button', { name: /Sort by Priority, currently ascending/ }),
    )

    expect(screen.getByRole('heading', { level: 3, name: /^Overdue\s+1$/ })).toBeTruthy()
    expect(screen.getByRole('heading', { level: 3, name: /^Today\s+1$/ })).toBeTruthy()
  })

  it('hides child tasks from top-level rows and expands them on demand', async () => {
    const parent = task({
      uid: 'issue-parent',
      short_id: 'parent',
      qualified_id: 'example-project#parent',
      title: 'Parent task',
      child_counts: { open: 1, total: 1 },
    })
    const child = task({
      uid: 'issue-child',
      short_id: 'child',
      qualified_id: 'example-project#child',
      title: 'Child task',
      parent_short_id: parent.short_id,
    })
    const selected: string[] = []

    render(IssueCollection, {
      props: {
        currentView: viewWithIssues([parent, child]),
        issueCatalog: [parent, child],
        selectedIssueUID: null,
        loading: false,
        onSelect: (issue: KataTaskSummary) => selected.push(issue.uid),
      },
    })

    expect(screen.getByText('Parent task')).toBeTruthy()
    expect(screen.queryByText('Child task')).toBeNull()
    expect(screen.getByText('2 tasks')).toBeTruthy()

    const parentRow = screen.getByRole('button', { name: /Parent task/ })
    await fireEvent.keyDown(parentRow, { key: 'ArrowRight' })

    const childRow = await screen.findByRole('button', { name: /Child task/ })
    expect(childRow).toBeTruthy()
    expect(parentRow.getAttribute('aria-expanded')).toBe('true')
    expect(screen.getByText('2 tasks')).toBeTruthy()
    parentRow.focus()
    await fireEvent.keyDown(parentRow, { key: 'j' })
    await fireEvent.keyUp(childRow, { key: 'j' })
    expect(document.activeElement).toBe(childRow)
    await waitFor(() => {
      expect(selected[selected.length - 1]).toBe('issue-child')
    })

    await fireEvent.keyDown(parentRow, { key: 'ArrowLeft' })
    await waitFor(() => {
      expect(parentRow.getAttribute('aria-expanded')).toBe('false')
    })
    expect(screen.queryByRole('button', { name: /Child task/ })).toBeNull()
  })

  it.each([
    ['same group', true],
    ['different groups', false],
  ] as const)(
    'shows a task under its parent only when they share a group (%s)',
    async (_caseName, sameGroup) => {
      const parent = task({
        uid: 'issue-parent',
        short_id: 'parent',
        qualified_id: 'example-project#parent',
        title: 'Parent task',
        child_counts: { open: 1, total: 1 },
        metadata: { deadline_on: sameGroup ? '2026-05-15' : '2026-05-16' },
      })
      const child = task({
        uid: 'issue-child',
        short_id: 'child',
        qualified_id: 'example-project#child',
        title: 'Child task',
        parent_short_id: parent.short_id,
        metadata: { deadline_on: '2026-05-15' },
      })
      const groups = sameGroup
        ? [{ id: 'overdue', title: 'Overdue', issues: [parent, child] }]
        : [
            { id: 'overdue', title: 'Overdue', issues: [child] },
            { id: 'today', title: 'Today', issues: [parent] },
          ]
      render(IssueCollection, {
        props: {
          currentView: { name: 'today', fetched_at: currentView.fetched_at, groups },
          issueCatalog: [parent, child],
          selectedIssueUID: null,
          loading: false,
          onSelect: () => {},
        },
      })

      const parentRow = screen.getByRole('button', { name: /Parent task/ })
      const initialChildRows = screen.queryAllByRole('button', { name: /Child task/ })
      expect(initialChildRows).toHaveLength(sameGroup ? 0 : 1)
      if (!sameGroup) expect(initialChildRows[0]!.classList.contains('row--child')).toBe(false)

      await fireEvent.keyDown(parentRow, { key: 'ArrowRight' })

      await waitFor(() => {
        expect(screen.getAllByRole('button', { name: /Child task/ })).toHaveLength(1)
      })
      expect(
        screen.getByRole('button', { name: /Child task/ }).classList.contains('row--child'),
      ).toBe(sameGroup)
    },
  )

  it('bounds identity reads as Logbook date groups increase', async () => {
    const issueCount = 128
    const readsByGroupCount: number[] = []

    // Keep the issue count fixed so extra groups cannot justify rescanning every issue.
    for (const groupCount of [4, 64]) {
      let identityReads = 0
      const groups = Array.from({ length: groupCount }, (_, groupIndex) => {
        const date = new Date(Date.UTC(2026, 0, groupIndex + 1)).toISOString().slice(0, 10)
        const issues = Array.from({ length: issueCount / groupCount }, (_, issueIndex) => {
          const shortID = `task-${groupIndex}-${issueIndex}`
          const issue = task({
            uid: `issue-${shortID}`,
            short_id: shortID,
            qualified_id: `example-project#${shortID}`,
            title: shortID,
            status: 'closed',
            closed_at: `${date}T08:00:00Z`,
          })
          Object.defineProperty(issue, 'short_id', {
            enumerable: true,
            get() {
              identityReads += 1
              return shortID
            },
          })
          return issue
        })
        return { id: date, title: date, issues }
      })
      const { unmount } = render(IssueCollection, {
        props: {
          currentView: { name: 'logbook', fetched_at: currentView.fetched_at, groups },
          selectedIssueUID: null,
          loading: false,
          onSelect: () => {},
        },
      })

      await fireEvent.keyDown(visibleRows()[0]!, { key: 'End' })
      expect(visibleRows()).toHaveLength(issueCount)
      readsByGroupCount.push(identityReads)
      unmount()
    }

    // Sixteen times as many groups should stay within a generous constant factor.
    expect(readsByGroupCount[1]).toBeLessThan(readsByGroupCount[0]! * 3)
  })

  it('uses the actual parent identity for cross-project hierarchy', async () => {
    const parent = task({
      uid: 'issue-cross-project-parent',
      project_id: 2,
      project_uid: 'project-example',
      project_name: 'example-project',
      short_id: 'parent',
      qualified_id: 'example-project#parent',
      title: 'Cross-project parent',
      child_counts: { open: 1, total: 1 },
    })
    const child = task({
      uid: 'issue-cross-project-child',
      project_id: 3,
      project_uid: 'project-workspace',
      project_name: 'example-workspace',
      short_id: 'child',
      qualified_id: 'example-workspace#child',
      title: 'Cross-project child',
      parent: { uid: parent.uid, short_id: parent.short_id },
      parent_short_id: parent.short_id,
    })
    render(IssueCollection, {
      props: {
        currentView: viewWithIssues([parent, child]),
        issueCatalog: [parent, child],
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    expect(screen.queryByRole('button', { name: /Cross-project child/ })).toBeNull()
    await fireEvent.keyDown(screen.getByRole('button', { name: /Cross-project parent/ }), {
      key: 'ArrowRight',
    })
    expect(await screen.findAllByRole('button', { name: /Cross-project child/ })).toHaveLength(1)
  })

  it.each(['updated', 'due'] as const)(
    'keeps cross-project children in the task tree when sorting by %s',
    async (sortKey) => {
      window.localStorage.setItem(
        'kata:issue-sort/v1',
        JSON.stringify({ key: sortKey, direction: sortKey === 'due' ? 'asc' : 'desc' }),
      )
      const parent = task({
        uid: 'issue-cross-project-parent',
        project_id: 2,
        project_uid: 'project-example',
        project_name: 'example-project',
        short_id: 'parent',
        qualified_id: 'example-project#parent',
        title: 'Cross-project parent',
        child_counts: { open: 1, total: 1 },
      })
      const child = task({
        uid: 'issue-cross-project-child',
        project_id: 3,
        project_uid: 'project-workspace',
        project_name: 'example-workspace',
        short_id: 'child',
        qualified_id: 'example-workspace#child',
        title: 'Cross-project child',
        parent: { uid: parent.uid, short_id: parent.short_id },
        parent_short_id: parent.short_id,
        deadline_on_date: '2026-05-01',
      })
      const middle = task({ uid: 'middle', title: 'Middle', deadline_on_date: '2026-05-10' })
      render(IssueCollection, {
        props: {
          currentView: {
            name: 'all',
            fetched_at: '2026-05-16T10:00:00Z',
            groups: [
              { id: 'project-example', title: 'example-project', issues: [middle, parent] },
              { id: 'project-workspace', title: 'example-workspace', issues: [child] },
            ],
          },
          issueCatalog: [parent, child, middle],
          selectedIssueUID: null,
          loading: false,
          onSelect: () => {},
        },
      })

      expect(screen.queryByRole('button', { name: /Cross-project child/ })).toBeNull()
      if (sortKey === 'due') {
        expect(visibleRows().map((row) => row.dataset.uid)).toEqual([parent.uid, middle.uid])
      }
      const parentRow = screen.getByRole('button', { name: /Cross-project parent/ })
      await fireEvent.keyDown(parentRow, { key: 'ArrowRight' })
      const childRow = await screen.findByRole('button', { name: /Cross-project child/ })
      expect(childRow.classList.contains('row--child')).toBe(true)
    },
  )

  it('says nothing matched only while a search or filter is on', () => {
    const props = {
      currentView: viewWithIssues([]),
      selectedIssueUID: null,
      loading: false,
      onSelect: () => {},
    }
    const { unmount } = render(IssueCollection, { props })
    expect(screen.getByText('No tasks')).toBeTruthy()
    expect(screen.queryByText('Adjust the search or clear filters.')).toBeNull()
    unmount()

    render(IssueCollection, { props: { ...props, filtered: true } })
    expect(screen.getByText('No tasks match')).toBeTruthy()
    expect(screen.getByText('Adjust the search or clear filters.')).toBeTruthy()
  })

  it('renders a matched child as a top-level row when its parent is absent', async () => {
    // A search or filter can surface a child whose parent is not in the
    // result set. The child has a parent_short_id, but with no visible
    // ancestor to fold into it must still render as its own row instead of
    // being dropped — otherwise the header counts it while the list shows
    // "No tasks".
    const child = task({
      uid: 'issue-child',
      short_id: 'child',
      qualified_id: 'example-project#child',
      title: 'Child task',
      parent_short_id: 'parent',
    })

    render(IssueCollection, {
      props: {
        currentView: viewWithIssues([child]),
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    expect(screen.getByRole('button', { name: /Child task/ })).toBeTruthy()
    expect(screen.queryByText('No tasks')).toBeNull()
    expect(screen.getByText('1 task')).toBeTruthy()
  })

  it('expands nested child rows beyond one level', async () => {
    const parent = task({
      uid: 'issue-parent',
      short_id: 'parent',
      qualified_id: 'example-project#parent',
      title: 'Parent task',
      child_counts: { open: 1, total: 1 },
    })
    const child = task({
      uid: 'issue-child',
      short_id: 'child',
      qualified_id: 'example-project#child',
      title: 'Child task',
      child_counts: { open: 1, total: 1 },
      parent_short_id: parent.short_id,
    })
    const grandchild = task({
      uid: 'issue-grandchild',
      short_id: 'grandchild',
      qualified_id: 'example-project#grandchild',
      title: 'Grandchild task',
      parent_short_id: child.short_id,
    })
    render(IssueCollection, {
      props: {
        currentView: viewWithIssues([parent]),
        issueCatalog: [parent, child, grandchild],
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    const parentRow = screen.getByRole('button', { name: /Parent task/ })
    await fireEvent.keyDown(parentRow, { key: 'ArrowRight' })

    const childRow = await screen.findByRole('button', { name: /Child task/ })
    expect(childRow.getAttribute('aria-expanded')).toBe('false')

    await fireEvent.keyDown(childRow, { key: 'ArrowRight' })

    const grandchildRow = await screen.findByRole('button', { name: /Grandchild task/ })
    expect(grandchildRow.classList.contains('row--child')).toBe(true)
  })

  it('expands and collapses every visible task tree from the header controls', async () => {
    const parent = task({
      uid: 'issue-parent',
      short_id: 'parent',
      qualified_id: 'example-project#parent',
      title: 'Parent task',
      child_counts: { open: 1, total: 1 },
    })
    const child = task({
      uid: 'issue-child',
      short_id: 'child',
      qualified_id: 'example-project#child',
      title: 'Child task',
      child_counts: { open: 1, total: 1 },
      parent_short_id: parent.short_id,
    })
    const grandchild = task({
      uid: 'issue-grandchild',
      short_id: 'grandchild',
      qualified_id: 'example-project#grandchild',
      title: 'Grandchild task',
      parent_short_id: child.short_id,
    })
    render(IssueCollection, {
      props: {
        currentView: viewWithIssues([parent]),
        issueCatalog: [parent, child, grandchild],
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    const expandAll = screen.getByRole('button', { name: 'Expand all tasks' })

    await fireEvent.click(expandAll)

    const parentRow = screen.getByRole('button', { name: /Parent task/ })
    const childRow = await screen.findByRole('button', { name: /Child task/ })
    const grandchildRow = await screen.findByRole('button', { name: /Grandchild task/ })
    expect(parentRow.getAttribute('aria-expanded')).toBe('true')
    expect(childRow.getAttribute('aria-expanded')).toBe('true')
    expect(grandchildRow.classList.contains('row--child')).toBe(true)
    const collapseAll = screen.getByRole('button', { name: 'Collapse all tasks' })

    await fireEvent.click(collapseAll)

    await waitFor(() => {
      expect(parentRow.getAttribute('aria-expanded')).toBe('false')
    })
    expect(screen.queryByRole('button', { name: /Child task/ })).toBeNull()
    expect(screen.queryByRole('button', { name: /Grandchild task/ })).toBeNull()
  })

  it('j and k move focus and selection through rows', async () => {
    const selected: string[] = []
    render(IssueCollection, {
      props: {
        currentView,
        selectedIssueUID: null,
        loading: false,
        onSelect: (issue: KataTaskSummary) => selected.push(issue.uid),
      },
    })

    const rows = visibleRows()
    rows[0]!.focus()
    await fireEvent.keyDown(rows[0]!, { key: 'j' })
    await fireEvent.keyUp(rows[1]!, { key: 'j' })
    expect(document.activeElement).toBe(rows[1])
    await waitFor(() => {
      expect(selected[selected.length - 1]).toBe(rows[1]!.dataset.uid)
    })

    await fireEvent.keyDown(rows[1]!, { key: 'k' })
    await fireEvent.keyUp(rows[0]!, { key: 'k' })
    expect(document.activeElement).toBe(rows[0])
    await waitFor(() => {
      expect(selected[selected.length - 1]).toBe(rows[0]!.dataset.uid)
    })
  })

  it('debounces keyboard navigation so only the final row is selected', async () => {
    const { selected, rows } = renderKeyboardList(viewWithIssues([...baseIssues, thirdIssue()]))
    await fireEvent.keyDown(rows[0]!, { key: 'j' })
    await fireEvent.keyDown(rows[1]!, { key: 'j', repeat: true })
    await fireEvent.keyUp(rows[2]!, { key: 'j' })
    expect(document.activeElement).toBe(rows[2])
    expect(selected).toEqual([])

    vi.advanceTimersByTime(50)
    expect(selected).toEqual([rows[2]!.dataset.uid])
  })

  it('holds selection while a navigation key repeats slower than the debounce', async () => {
    const { selected, rows } = renderKeyboardList(viewWithIssues([...baseIssues, thirdIssue()]))
    // OS key-repeat slower than the 50ms debounce: each repeat arrives
    // after the timer has already expired. The held key must keep the
    // selection pending so intermediate rows never commit.
    await fireEvent.keyDown(rows[0]!, { key: 'j' })
    vi.advanceTimersByTime(100)
    expect(selected).toEqual([])

    await fireEvent.keyDown(rows[1]!, { key: 'j', repeat: true })
    vi.advanceTimersByTime(100)
    expect(selected).toEqual([])

    await fireEvent.keyUp(rows[2]!, { key: 'j' })
    vi.advanceTimersByTime(50)
    expect(selected).toEqual([rows[2]!.dataset.uid])
  })

  it('commits the selection when Shift is released before the navigation key', async () => {
    const { selected, rows } = renderKeyboardList()
    // Shift+g jumps to the end; the keydown reports key "G" but releasing
    // Shift first makes the keyup report key "g". The physical code is
    // stable across both, so the held entry must still clear.
    await fireEvent.keyDown(rows[0]!, { key: 'G', code: 'KeyG', shiftKey: true })
    expect(document.activeElement).toBe(rows[rows.length - 1])
    vi.advanceTimersByTime(50)
    expect(selected).toEqual([])

    await fireEvent.keyUp(rows[rows.length - 1]!, { key: 'g', code: 'KeyG' })
    vi.advanceTimersByTime(50)
    expect(selected).toEqual([rows[rows.length - 1]!.dataset.uid])
  })

  it('drops a pending keyboard selection when workspace navigation begins', async () => {
    vi.useFakeTimers()
    const selected: string[] = []
    const props = {
      currentView,
      selectedIssueUID: null,
      loading: false,
      navigationGeneration: 0,
      onSelect: (issue: KataTaskSummary) => selected.push(issue.uid),
    }
    const { rerender } = render(IssueCollection, { props })

    const rows = visibleRows()
    rows[0]!.focus()
    await fireEvent.keyDown(rows[0]!, { key: 'j' })

    // Navigation starts while the key is still held: the view data has
    // not arrived yet (same currentView, no remount), so only the
    // generation bump can stop the release from committing stale.
    await rerender({ ...props, navigationGeneration: 1 })
    await fireEvent.keyUp(rows[1]!, { key: 'j' })
    vi.advanceTimersByTime(100)
    expect(selected).toEqual([])
  })

  it('clicking a row selects immediately and cancels a pending keyboard selection', async () => {
    const { selected, rows } = renderKeyboardList()
    await fireEvent.keyDown(rows[0]!, { key: 'j' })
    expect(selected).toEqual([])

    await fireEvent.click(rows[0]!)
    expect(selected).toEqual([rows[0]!.dataset.uid])

    await fireEvent.keyUp(rows[0]!, { key: 'j' })
    vi.advanceTimersByTime(100)
    expect(selected).toEqual([rows[0]!.dataset.uid])
  })

  it('Home and End jump to first and last rows', async () => {
    render(IssueCollection, {
      props: {
        currentView,
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    const rows = visibleRows()
    rows[0]!.focus()
    await fireEvent.keyDown(rows[0]!, { key: 'End' })
    expect(document.activeElement).toBe(rows[rows.length - 1])

    await fireEvent.keyDown(rows[rows.length - 1]!, { key: 'Home' })
    expect(document.activeElement).toBe(rows[0])
  })

  it('resets expanded child rows when resetGeneration changes', async () => {
    const parent = task({
      uid: 'issue-parent',
      short_id: 'parent',
      qualified_id: 'example-project#parent',
      title: 'Parent task',
      child_counts: { open: 1, total: 1 },
    })
    const child = task({
      uid: 'issue-child',
      short_id: 'child',
      qualified_id: 'example-project#child',
      title: 'Child task',
      parent_short_id: parent.short_id,
    })
    const { rerender } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([parent]),
        issueCatalog: [parent, child],
        selectedIssueUID: null,
        loading: false,
        resetGeneration: 0,
        onSelect: () => {},
      },
    })

    const parentRow = screen.getByRole('button', { name: /Parent task/ })
    await fireEvent.keyDown(parentRow, { key: 'ArrowRight' })
    expect(await screen.findByRole('button', { name: /Child task/ })).toBeTruthy()

    await rerender({
      currentView: viewWithIssues([parent]),
      issueCatalog: [parent, child],
      selectedIssueUID: null,
      loading: false,
      resetGeneration: 1,
      onSelect: () => {},
    })

    await waitFor(() => {
      expect(screen.queryByRole('button', { name: /Child task/ })).toBeNull()
    })
  })

  it('keeps expanded child rows across live refreshes until resetGeneration changes', async () => {
    const parent = task({
      uid: 'issue-parent',
      short_id: 'parent',
      qualified_id: 'example-project#parent',
      title: 'Parent task',
      child_counts: { open: 1, total: 1 },
    })
    const child = task({
      uid: 'issue-child',
      short_id: 'child',
      qualified_id: 'example-project#child',
      title: 'Child task',
      parent_short_id: parent.short_id,
    })
    const { rerender } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([parent]),
        issueCatalog: [parent, child],
        selectedIssueUID: null,
        loading: false,
        resetGeneration: 0,
        onSelect: () => {},
      },
    })

    const parentRow = screen.getByRole('button', { name: /Parent task/ })
    await fireEvent.keyDown(parentRow, { key: 'ArrowRight' })
    expect(await screen.findByRole('button', { name: /Child task/ })).toBeTruthy()

    await rerender({
      currentView: {
        ...viewWithIssues([{ ...parent, updated_at: '2026-05-17T08:00:00Z' }]),
        fetched_at: '2026-05-17T10:00:00Z',
      },
      issueCatalog: [{ ...parent, updated_at: '2026-05-17T08:00:00Z' }, child],
      selectedIssueUID: null,
      loading: false,
      resetGeneration: 0,
      onSelect: () => {},
    })

    expect(screen.getByRole('button', { name: /Child task/ })).toBeTruthy()
    expect(screen.getByRole('button', { name: /Parent task/ }).getAttribute('aria-expanded')).toBe(
      'true',
    )
  })

  it('reveals a hidden selected child when structural reset and reveal arrive together', async () => {
    const root = task({
      uid: 'issue-reset-reveal-root',
      short_id: 'reset-reveal-root',
      qualified_id: 'example-project#reset-reveal-root',
      title: 'Reset reveal root',
      child_counts: { open: 1, total: 1 },
    })
    const child = task({
      uid: 'issue-reset-reveal-child',
      short_id: 'reset-reveal-child',
      qualified_id: 'example-project#reset-reveal-child',
      title: 'Reset reveal child',
      parent_short_id: root.short_id,
    })
    const scrollIntoView = vi.fn()
    vi.spyOn(Element.prototype, 'scrollIntoView').mockImplementation(scrollIntoView)
    const { rerender } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([root]),
        issueCatalog: [root, child],
        selectedIssueUID: null,
        loading: false,
        resetGeneration: 0,
        onSelect: () => {},
      },
    })
    const refreshedRoot = { ...root, revision: root.revision + 1 }

    await rerender({
      currentView: viewWithIssues([refreshedRoot]),
      issueCatalog: [refreshedRoot, child],
      selectedIssueUID: child.uid,
      loading: false,
      resetGeneration: 1,
      revealRequest: { uid: child.uid, chain: [refreshedRoot, child], generation: 1 },
      onSelect: () => {},
    })

    expect(await screen.findByRole('button', { name: /Reset reveal child/ })).toBeTruthy()
    expect(
      screen.getByRole('button', { name: /Reset reveal root/ }).getAttribute('aria-expanded'),
    ).toBe('true')
    await waitFor(() => expect(scrollIntoView).toHaveBeenCalledWith({ block: 'nearest' }))
  })

  it('expands restored ancestors root-first and scrolls the selected row nearest', async () => {
    const root = task({
      uid: 'issue-reveal-root',
      short_id: 'reveal-root',
      qualified_id: 'example-project#reveal-root',
      title: 'Root task',
    })
    const parent = task({
      uid: 'issue-reveal-parent',
      short_id: 'reveal-parent',
      qualified_id: 'example-project#reveal-parent',
      title: 'Parent task',
      parent_short_id: root.short_id,
    })
    const child = task({
      uid: 'issue-reveal-child',
      short_id: 'reveal-child',
      qualified_id: 'example-project#reveal-child',
      title: 'Child task',
      parent_short_id: parent.short_id,
    })
    const scrollIntoView = vi.fn()
    vi.spyOn(Element.prototype, 'scrollIntoView').mockImplementation(scrollIntoView)
    const { rerender } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([child]),
        issueCatalog: [root, parent, child],
        selectedIssueUID: child.uid,
        loading: false,
        onSelect: () => {},
      },
    })

    await rerender({
      currentView: viewWithIssues([child]),
      issueCatalog: [root, parent, child],
      selectedIssueUID: child.uid,
      loading: false,
      revealRequest: { uid: child.uid, chain: [root, parent, child], generation: 1 },
      onSelect: () => {},
    })

    const rootRow = await screen.findByRole('button', { name: /Root task/ })
    const childRow = screen.getByRole('button', { name: /Child task/ })
    await waitFor(() => expect(scrollIntoView).toHaveBeenCalledWith({ block: 'nearest' }))
    expect(rootRow.getAttribute('aria-expanded')).toBe('true')
    expect(screen.getByRole('button', { name: /Parent task/ }).getAttribute('aria-expanded')).toBe(
      'true',
    )
    expect(screen.getAllByRole('button', { name: /Child task/ })).toHaveLength(1)
    expect(document.activeElement).not.toBe(childRow)
  })

  it('merges a restored reveal chain with authoritative siblings during expand all', async () => {
    const root = task({
      uid: 'issue-reveal-root',
      short_id: 'reveal-root',
      qualified_id: 'example-project#reveal-root',
      title: 'Root task',
      child_counts: { open: 2, total: 2 },
    })
    const restoredChild = task({
      uid: 'issue-reveal-child',
      short_id: 'reveal-child',
      qualified_id: 'example-project#reveal-child',
      title: 'Restored child',
      child_counts: { open: 1, total: 1 },
      parent_short_id: root.short_id,
    })
    const restoredGrandchild = task({
      uid: 'issue-reveal-restored-grandchild',
      short_id: 'reveal-restored-grandchild',
      qualified_id: 'example-project#reveal-restored-grandchild',
      title: 'Restored grandchild',
      parent_short_id: restoredChild.short_id,
    })
    const sibling = task({
      uid: 'issue-reveal-sibling',
      short_id: 'reveal-sibling',
      qualified_id: 'example-project#reveal-sibling',
      title: 'Sibling task',
      child_counts: { open: 1, total: 1 },
      parent_short_id: root.short_id,
    })
    const grandchild = task({
      uid: 'issue-reveal-grandchild',
      short_id: 'reveal-grandchild',
      qualified_id: 'example-project#reveal-grandchild',
      title: 'Sibling grandchild',
      parent_short_id: sibling.short_id,
    })
    const issueCatalog = [root, restoredChild, restoredGrandchild, sibling, grandchild]

    const { rerender } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([restoredChild]),
        issueCatalog,
        selectedIssueUID: restoredChild.uid,
        loading: false,
        onSelect: () => {},
      },
    })

    await rerender({
      currentView: viewWithIssues([restoredChild]),
      issueCatalog,
      selectedIssueUID: restoredChild.uid,
      loading: false,
      revealRequest: { uid: restoredChild.uid, chain: [root, restoredChild], generation: 1 },
      onSelect: () => {},
    })

    expect(await screen.findByRole('button', { name: /Sibling task/ })).toBeTruthy()
    expect(screen.getAllByRole('button', { name: /Restored child/ })).toHaveLength(1)

    await fireEvent.click(screen.getByRole('button', { name: 'Expand all tasks' }))

    expect(await screen.findByRole('button', { name: /Sibling grandchild/ })).toBeTruthy()
    expect(await screen.findByRole('button', { name: /Restored grandchild/ })).toBeTruthy()
    expect(screen.getAllByRole('button', { name: /Restored child/ })).toHaveLength(1)

    await rerender({
      currentView: viewWithIssues([root]),
      issueCatalog,
      selectedIssueUID: null,
      loading: false,
      revealRequest: null,
      onSelect: () => {},
    })
    expect(screen.getByRole('button', { name: /Restored child/ })).toBeTruthy()
    expect(screen.getByRole('button', { name: /Restored grandchild/ })).toBeTruthy()
  })

  it('keeps a contextual successor visible without admitting unrelated filtered siblings', async () => {
    const root = task({
      uid: 'issue-filtered-reveal-root',
      short_id: 'filtered-reveal-root',
      qualified_id: 'example-project#filtered-reveal-root',
      title: 'Filtered reveal root',
      child_counts: { open: 1, total: 3 },
    })
    const contextualChild = task({
      uid: 'issue-filtered-contextual-child',
      short_id: 'filtered-contextual-child',
      qualified_id: 'example-project#filtered-contextual-child',
      title: 'Closed contextual child',
      status: 'closed',
      parent_short_id: root.short_id,
    })
    const openSibling = task({
      uid: 'issue-filtered-open-sibling',
      short_id: 'filtered-open-sibling',
      qualified_id: 'example-project#filtered-open-sibling',
      title: 'Open sibling',
      parent_short_id: root.short_id,
    })
    const closedSibling = task({
      uid: 'issue-filtered-closed-sibling',
      short_id: 'filtered-closed-sibling',
      qualified_id: 'example-project#filtered-closed-sibling',
      title: 'Unrelated closed sibling',
      status: 'closed',
      parent_short_id: root.short_id,
    })
    const issueCatalog = [root, closedSibling, openSibling, contextualChild]

    const { rerender } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([root]),
        issueCatalog,
        selectedIssueUID: contextualChild.uid,
        loading: false,
        statusFilter: 'open',
        onSelect: () => {},
      },
    })

    await rerender({
      currentView: viewWithIssues([root]),
      issueCatalog,
      selectedIssueUID: contextualChild.uid,
      loading: false,
      statusFilter: 'open',
      revealRequest: {
        uid: contextualChild.uid,
        chain: [root, contextualChild],
        generation: 1,
      },
      onSelect: () => {},
    })

    expect(await screen.findByRole('button', { name: /Closed contextual child/ })).toBeTruthy()
    expect(screen.getByRole('button', { name: /Open sibling/ })).toBeTruthy()
    expect(screen.queryByRole('button', { name: /Unrelated closed sibling/ })).toBeNull()
  })

  it('drops a synthetic reveal successor and its owned expansion after reveal cleanup', async () => {
    const root = task({
      uid: 'issue-reveal-root-cleanup',
      short_id: 'reveal-root-cleanup',
      qualified_id: 'example-project#reveal-root-cleanup',
      title: 'Cleanup root',
      child_counts: { open: 1, total: 1 },
    })
    const restoredChild = task({
      uid: 'issue-reveal-child-cleanup',
      short_id: 'reveal-child-cleanup',
      qualified_id: 'example-project#reveal-child-cleanup',
      title: 'Temporary restored child',
      parent_short_id: root.short_id,
    })
    const { rerender } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([restoredChild]),
        issueCatalog: [root, restoredChild],
        selectedIssueUID: restoredChild.uid,
        loading: false,
        onSelect: () => {},
      },
    })

    await rerender({
      currentView: viewWithIssues([restoredChild]),
      issueCatalog: [root, restoredChild],
      selectedIssueUID: restoredChild.uid,
      loading: false,
      revealRequest: { uid: restoredChild.uid, chain: [root, restoredChild], generation: 1 },
      onSelect: () => {},
    })
    expect(await screen.findByRole('button', { name: /Temporary restored child/ })).toBeTruthy()

    await rerender({
      currentView: viewWithIssues([root]),
      issueCatalog: [root],
      selectedIssueUID: null,
      loading: false,
      revealRequest: null,
      onSelect: () => {},
    })

    await waitFor(() =>
      expect(screen.queryByRole('button', { name: /Temporary restored child/ })).toBeNull(),
    )
    expect(
      screen.getByRole('button', { name: /Cleanup root/ }).getAttribute('aria-expanded'),
    ).toBeNull()
  })

  it('releases the previous reveal expansion when a newer chain supersedes it', async () => {
    const oldRoot = task({
      uid: 'issue-old-reveal-root',
      short_id: 'old-reveal-root',
      qualified_id: 'example-project#old-reveal-root',
      title: 'Old reveal root',
      child_counts: { open: 1, total: 1 },
    })
    const oldChild = task({
      uid: 'issue-old-reveal-child',
      short_id: 'old-reveal-child',
      qualified_id: 'example-project#old-reveal-child',
      title: 'Old reveal child',
      parent_short_id: oldRoot.short_id,
    })
    const newRoot = task({
      uid: 'issue-new-reveal-root',
      short_id: 'new-reveal-root',
      qualified_id: 'example-project#new-reveal-root',
      title: 'New reveal root',
      child_counts: { open: 1, total: 1 },
    })
    const newChild = task({
      uid: 'issue-new-reveal-child',
      short_id: 'new-reveal-child',
      qualified_id: 'example-project#new-reveal-child',
      title: 'New reveal child',
      parent_short_id: newRoot.short_id,
    })
    const issueCatalog = [oldRoot, oldChild, newRoot, newChild]

    const { rerender } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([oldRoot, newRoot]),
        issueCatalog,
        selectedIssueUID: oldChild.uid,
        loading: false,
        onSelect: () => {},
      },
    })

    await rerender({
      currentView: viewWithIssues([oldRoot, newRoot]),
      issueCatalog,
      selectedIssueUID: oldChild.uid,
      loading: false,
      revealRequest: { uid: oldChild.uid, chain: [oldRoot, oldChild], generation: 1 },
      onSelect: () => {},
    })
    expect(await screen.findByRole('button', { name: /Old reveal child/ })).toBeTruthy()
    expect(
      screen.getByRole('button', { name: /Old reveal root/ }).getAttribute('aria-expanded'),
    ).toBe('true')

    await rerender({
      currentView: viewWithIssues([oldRoot, newRoot]),
      issueCatalog,
      selectedIssueUID: newChild.uid,
      loading: false,
      revealRequest: { uid: newChild.uid, chain: [newRoot, newChild], generation: 2 },
      onSelect: () => {},
    })

    expect(await screen.findByRole('button', { name: /New reveal child/ })).toBeTruthy()
    expect(
      screen.getByRole('button', { name: /Old reveal root/ }).getAttribute('aria-expanded'),
    ).toBe('false')
    expect(
      screen.getByRole('button', { name: /New reveal root/ }).getAttribute('aria-expanded'),
    ).toBe('true')
    expect(screen.queryByRole('button', { name: /Old reveal child/ })).toBeNull()
  })

  it('preserves a user-owned expansion when reveal cleanup crosses the same chain', async () => {
    const root = task({
      uid: 'issue-user-expanded-root',
      short_id: 'user-expanded-root',
      qualified_id: 'example-project#user-expanded-root',
      title: 'User expanded root',
      child_counts: { open: 1, total: 1 },
    })
    const child = task({
      uid: 'issue-user-expanded-child',
      short_id: 'user-expanded-child',
      qualified_id: 'example-project#user-expanded-child',
      title: 'User expanded child',
      parent_short_id: root.short_id,
    })
    const { rerender } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([root]),
        issueCatalog: [root, child],
        selectedIssueUID: null,
        loading: false,
        onSelect: () => {},
      },
    })

    const rootRow = screen.getByRole('button', { name: /User expanded root/ })
    await fireEvent.keyDown(rootRow, { key: 'ArrowRight' })
    expect(await screen.findByRole('button', { name: /User expanded child/ })).toBeTruthy()

    await rerender({
      currentView: viewWithIssues([root]),
      issueCatalog: [root, child],
      selectedIssueUID: child.uid,
      loading: false,
      revealRequest: { uid: child.uid, chain: [root, child], generation: 1 },
      onSelect: () => {},
    })
    await rerender({
      currentView: viewWithIssues([root]),
      issueCatalog: [root, child],
      selectedIssueUID: null,
      loading: false,
      revealRequest: null,
      onSelect: () => {},
    })

    expect(
      screen.getByRole('button', { name: /User expanded root/ }).getAttribute('aria-expanded'),
    ).toBe('true')
    expect(screen.getByRole('button', { name: /User expanded child/ })).toBeTruthy()
  })

  it('continues a seeded reveal chain from the accepted catalog', async () => {
    const root = task({
      uid: 'issue-reveal-root-failure',
      short_id: 'reveal-root-failure',
      qualified_id: 'example-project#reveal-root-failure',
      title: 'Fallback root',
    })
    const child = task({
      uid: 'issue-reveal-child-failure',
      short_id: 'reveal-child-failure',
      qualified_id: 'example-project#reveal-child-failure',
      title: 'Fallback child',
      parent_short_id: root.short_id,
    })
    const { rerender } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([child]),
        issueCatalog: [root, child],
        selectedIssueUID: child.uid,
        loading: false,
        onSelect: () => {},
      },
    })

    await rerender({
      currentView: viewWithIssues([child]),
      issueCatalog: [root, child],
      selectedIssueUID: child.uid,
      loading: false,
      revealRequest: { uid: child.uid, chain: [root, child], generation: 1 },
      onSelect: () => {},
    })

    const rootRow = await screen.findByRole('button', { name: /Fallback root/ })
    expect(await screen.findByRole('button', { name: /Fallback child/ })).toBeTruthy()
    expect(rootRow.getAttribute('aria-expanded')).toBe('true')
  })

  it('keeps group headings while scrolling to a restored top-level task', async () => {
    const scrollIntoView = vi.fn()
    vi.spyOn(Element.prototype, 'scrollIntoView').mockImplementation(scrollIntoView)

    const { rerender } = render(IssueCollection, {
      props: {
        currentView,
        selectedIssueUID: baseIssues[0]!.uid,
        loading: false,
        onSelect: () => {},
      },
    })
    await fireEvent.click(screen.getByRole('button', { name: /Sort by Priority/ }))

    await rerender({
      currentView,
      selectedIssueUID: baseIssues[0]!.uid,
      loading: false,
      revealRequest: { uid: baseIssues[0]!.uid, chain: [baseIssues[0]!], generation: 1 },
      onSelect: () => {},
    })

    await waitFor(() => expect(scrollIntoView).toHaveBeenCalledWith({ block: 'nearest' }))
    expect(screen.getByRole('heading', { level: 3, name: /^Overdue\s+1$/ })).toBeTruthy()
    expect(screen.getByRole('heading', { level: 3, name: /^Today\s+1$/ })).toBeTruthy()
  })

  it('does not reveal a non-ready ancestor for a ready task', async () => {
    const parent = task({
      uid: 'issue-blocked-parent',
      short_id: 'blocked-parent',
      qualified_id: 'example-project#blocked-parent',
      title: 'Blocked parent',
      child_counts: { open: 1, total: 1 },
    })
    const child = task({
      uid: 'issue-ready-child',
      short_id: 'ready-child',
      qualified_id: 'example-project#ready-child',
      title: 'Ready child',
      parent_short_id: parent.short_id,
    })
    render(IssueCollection, {
      props: {
        currentView: viewWithIssues([]),
        issueCatalog: [parent, child],
        selectedIssueUID: child.uid,
        loading: false,
        statusFilter: 'ready',
        readyIssueUIDs: new Set([child.uid]),
        revealRequest: { uid: child.uid, chain: [parent, child], generation: 1 },
        onSelect: () => {},
      },
    })

    expect(await screen.findByRole('button', { name: /Ready child/ })).toBeTruthy()
    expect(screen.queryByRole('button', { name: /Blocked parent/ })).toBeNull()
  })

  it('promotes a ready target instead of reconnecting it across a non-ready ancestor', async () => {
    const grandparent = task({
      uid: 'issue-ready-grandparent',
      short_id: 'ready-grandparent',
      qualified_id: 'example-project#ready-grandparent',
      title: 'Ready grandparent',
    })
    const parent = task({
      uid: 'issue-blocked-middle',
      short_id: 'blocked-middle',
      qualified_id: 'example-project#blocked-middle',
      title: 'Blocked middle',
      parent_short_id: grandparent.short_id,
    })
    const child = task({
      uid: 'issue-ready-target',
      short_id: 'ready-target',
      qualified_id: 'example-project#ready-target',
      title: 'Ready target',
      parent_short_id: parent.short_id,
    })

    render(IssueCollection, {
      props: {
        currentView: viewWithIssues([]),
        selectedIssueUID: child.uid,
        loading: false,
        statusFilter: 'ready',
        readyIssueUIDs: new Set([grandparent.uid, child.uid]),
        revealRequest: { uid: child.uid, chain: [grandparent, parent, child], generation: 1 },
        onSelect: () => {},
      },
    })

    expect(await screen.findByRole('button', { name: /Ready target/ })).toBeTruthy()
    expect(screen.queryByRole('button', { name: /Ready grandparent/ })).toBeNull()
    expect(screen.queryByRole('button', { name: /Blocked middle/ })).toBeNull()
  })

  it('clears reveal-owned expansion after ordinary row selection', async () => {
    const parent = task({
      uid: 'issue-reveal-parent',
      short_id: 'reveal-parent',
      qualified_id: 'example-project#reveal-parent',
      title: 'Parent task',
      child_counts: { open: 1, total: 1 },
    })
    const child = task({
      uid: 'issue-reveal-child',
      short_id: 'reveal-child',
      qualified_id: 'example-project#reveal-child',
      title: 'Child task',
      parent_short_id: parent.short_id,
    })
    const onSelect = vi.fn()
    const { rerender } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([parent, child]),
        issueCatalog: [parent, child],
        selectedIssueUID: child.uid,
        loading: false,
        onSelect,
      },
    })

    await rerender({
      currentView: viewWithIssues([parent, child]),
      issueCatalog: [parent, child],
      selectedIssueUID: child.uid,
      loading: false,
      revealRequest: { uid: child.uid, chain: [parent, child], generation: 1 },
      onSelect,
    })

    const childRow = await screen.findByRole('button', { name: /Child task/ })
    await fireEvent.click(childRow)

    await waitFor(() => expect(onSelect).toHaveBeenCalledWith(child))
    await waitFor(() => expect(screen.queryByRole('button', { name: /Child task/ })).toBeNull())
    expect(screen.getByRole('button', { name: /Parent task/ }).getAttribute('aria-expanded')).toBe(
      'false',
    )
  })

  it('uses the replacement snapshot catalog after the list resets', async () => {
    const parent = task({
      uid: 'issue-parent',
      short_id: 'parent',
      qualified_id: 'example-project#parent',
      title: 'Parent task',
      child_counts: { open: 1, total: 1 },
    })
    const staleChild = task({
      uid: 'issue-stale-child',
      short_id: 'stale-child',
      qualified_id: 'example-project#stale-child',
      title: 'Stale child',
      parent_short_id: parent.short_id,
    })
    const freshChild = task({
      uid: 'issue-fresh-child',
      short_id: 'fresh-child',
      qualified_id: 'example-project#fresh-child',
      title: 'Fresh child',
      parent_short_id: parent.short_id,
    })
    const { rerender } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues([parent]),
        issueCatalog: [parent, staleChild],
        selectedIssueUID: null,
        loading: false,
        resetGeneration: 0,
        onSelect: () => {},
      },
    })

    await fireEvent.keyDown(screen.getByRole('button', { name: /Parent task/ }), {
      key: 'ArrowRight',
    })
    expect(await screen.findByRole('button', { name: /Stale child/ })).toBeTruthy()
    await rerender({
      currentView: viewWithIssues([{ ...parent, updated_at: '2026-05-17T08:00:00Z' }]),
      issueCatalog: [{ ...parent, updated_at: '2026-05-17T08:00:00Z' }, freshChild],
      selectedIssueUID: null,
      loading: false,
      resetGeneration: 1,
      onSelect: () => {},
    })

    expect(screen.queryByRole('button', { name: /Stale child/ })).toBeNull()

    await fireEvent.keyDown(screen.getByRole('button', { name: /Parent task/ }), {
      key: 'ArrowRight',
    })
    expect(await screen.findByRole('button', { name: /Fresh child/ })).toBeTruthy()
    expect(screen.queryByRole('button', { name: /Stale child/ })).toBeNull()
  })

  it('keeps table-body direct children constant so overlayScrollbars does not observe every row', () => {
    const issues = Array.from({ length: 20 }, (_, index) =>
      task({
        id: 200 + index,
        uid: `issue-scroll-${index}`,
        short_id: `s${index}`,
        qualified_id: `example-project#s${index}`,
        title: `Scroll row ${index}`,
      }),
    )
    const { container } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues(issues),
        issueCatalog: issues,
        scopedProjectName: 'example-project',
        onSelect: vi.fn(),
      },
    })
    const tableBody = container.querySelector('.table-body')!
    expect(tableBody.querySelectorAll('.row-frame')).toHaveLength(20)
    expect(tableBody.children).toHaveLength(2)
    expect(tableBody.children[0]?.classList.contains('table-header')).toBe(true)
    expect(tableBody.children[1]?.querySelectorAll('.row-frame')).toHaveLength(20)
  })

  it('mounts the hover copy control only for the hovered or focused row', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText } })
    const onSelect = vi.fn()
    const { container } = render(IssueCollection, {
      props: {
        currentView: viewWithIssues(baseIssues),
        issueCatalog: baseIssues,
        onSelect,
      },
    })
    expect(screen.queryByRole('button', { name: /Copy task ID/ })).toBeNull()

    const firstRow = screen.getByRole('button', { name: /Review example project/ })
    await fireEvent.pointerOver(firstRow)
    expect(screen.getByRole('button', { name: 'Copy task ID pay-rent' })).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Copy task ID review-example' })).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Copy task ID pay-rent' }))
    expect(writeText).toHaveBeenCalledWith('pay-rent')
    expect(onSelect).not.toHaveBeenCalled()

    const rowsContainer = container.querySelector('.table-rows')!
    await fireEvent.pointerLeave(rowsContainer)
    expect(screen.queryByRole('button', { name: /Copy task ID/ })).toBeNull()

    const secondRow = screen.getByRole('button', { name: /Prepare summary/ })
    await fireEvent.focusIn(secondRow)
    expect(screen.getByRole('button', { name: 'Copy task ID review-example' })).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Copy task ID pay-rent' })).toBeNull()

    await fireEvent.focusOut(secondRow, { relatedTarget: null })
    expect(screen.queryByRole('button', { name: /Copy task ID/ })).toBeNull()
  })

  // A narrow list hides the ID column by CSS, so the copy control can't defer to it.
  it('offers the hover copy control with the ID column on', async () => {
    window.localStorage.setItem(KATA_TASK_COLUMNS_STORAGE_KEY, JSON.stringify(['id']))
    render(IssueCollection, {
      props: {
        currentView: viewWithIssues(baseIssues),
        issueCatalog: baseIssues,
        onSelect: vi.fn(),
      },
    })

    await fireEvent.pointerOver(screen.getByRole('button', { name: /Review example project/ }))
    expect(screen.getByRole('button', { name: 'Copy task ID pay-rent' })).toBeTruthy()
  })
})

// Shared setup for the fake-timer keyboard tests: renders the list,
// records selections, and focuses the first row ready for key events.
function renderKeyboardList(view: KataCurrentView = currentView) {
  vi.useFakeTimers()
  const selected: string[] = []
  render(IssueCollection, {
    props: {
      currentView: view,
      selectedIssueUID: null,
      loading: false,
      onSelect: (issue: KataTaskSummary) => selected.push(issue.uid),
    },
  })
  const rows = visibleRows()
  rows[0]!.focus()
  return { selected, rows }
}

function thirdIssue(): KataTaskSummary {
  return task({
    id: 103,
    uid: 'issue-water-plants',
    short_id: 'water-plants',
    qualified_id: 'Home#water-plants',
    title: 'Water plants',
    updated_at: '2026-05-13T08:00:00Z',
  })
}

function visibleRows(): HTMLElement[] {
  return screen
    .getAllByRole('button')
    .filter(
      (row): row is HTMLElement => row instanceof HTMLElement && row.classList.contains('row'),
    )
}

function visibleRowTitles(): string[] {
  return visibleRows()
    .filter((row) => !row.classList.contains('row--child'))
    .map((row) => row.querySelector('.title-text')?.textContent?.trim() ?? '')
}

function viewWithIssues(issues: KataTaskSummary[]): KataCurrentView {
  return {
    name: 'all',
    fetched_at: '2026-05-16T10:00:00Z',
    groups: [{ id: 'all', title: 'All Open', issues }],
  }
}

function task(overrides: Partial<KataTaskSummary>): KataTaskSummary {
  return {
    id: 1,
    uid: 'issue-uid',
    project_id: 2,
    project_uid: 'project-example',
    short_id: 'task',
    qualified_id: 'example-project#task',
    title: 'Task',
    status: 'open',
    project_name: 'example-project',
    metadata: {},
    revision: 1,
    author: 'user-a',
    owner: undefined,
    priority: undefined,
    labels: [],
    created_at: '2026-05-10T08:00:00Z',
    updated_at: '2026-05-15T08:00:00Z',
    ...overrides,
  }
}
