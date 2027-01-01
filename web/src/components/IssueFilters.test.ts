import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import { afterEach, describe, expect, test, vi } from 'vitest'

import type { KataProjectSummary, KataTaskSearchFilters } from '../lib/kata/types'
import IssueFilters from './IssueFilters.svelte'

const filters: KataTaskSearchFilters = {
  scope: { kind: 'all' },
  status: 'open',
  owner: '',
  label: '',
  query: '',
}

afterEach(cleanup)

describe('IssueFilters', () => {
  test('emits compact search and filter control changes', async () => {
    const changes: KataTaskSearchFilters[] = []
    const onChange = vi.fn((next: KataTaskSearchFilters) => {
      changes.push(next)
    })

    const { rerender } = render(IssueFilters, {
      props: {
        filters,
        projects,
        onChange,
      },
    })
    const applyLatest = async () => {
      const next = changes[changes.length - 1]
      expect(next).toBeTruthy()
      await rerender({ filters: next!, projects, onChange })
    }

    await fireEvent.input(screen.getByLabelText('Search tasks'), { target: { value: 'rent' } })
    await applyLatest()
    await fireEvent.click(screen.getByRole('combobox', { name: 'Status: Open' }))
    await fireEvent.click(screen.getByRole('option', { name: 'All' }))
    await applyLatest()
    await fireEvent.click(screen.getByRole('button', { name: 'Filter' }))
    await fireEvent.input(screen.getByLabelText('Owner'), { target: { value: 'user-a' } })
    await applyLatest()
    await fireEvent.input(screen.getByLabelText('Label'), { target: { value: 'health' } })
    await applyLatest()
    await fireEvent.click(screen.getByRole('button', { name: 'Project: All projects' }))
    const projectInput = screen.getByRole('combobox', { name: 'Project' })
    expect(document.activeElement).toBe(projectInput)
    await fireEvent.input(projectInput, { target: { value: 'proj exam' } })
    expect(screen.queryByRole('option', { name: /example-workspace/ })).toBeNull()
    await fireEvent.mouseDown(screen.getByRole('option', { name: /example-project/ }))

    await waitFor(() => expect(changes.length).toBeGreaterThanOrEqual(5))
    expect(changes[changes.length - 1]).toMatchObject({
      query: 'rent',
      status: 'all',
      owner: 'user-a',
      label: 'health',
      scope: { kind: 'project', project_uid: '91dc842b' },
    })
  })

  test('emits the Ready status filter', async () => {
    const onChange = vi.fn()
    render(IssueFilters, { props: { filters, projects, onChange } })

    await fireEvent.click(screen.getByRole('combobox', { name: 'Status: Open' }))
    await fireEvent.click(screen.getByRole('option', { name: 'Ready' }))

    expect(onChange).toHaveBeenCalledWith({ ...filters, status: 'ready' }, 'status')
  })

  test('emits a relationship filter', async () => {
    const onChange = vi.fn()
    render(IssueFilters, { props: { filters, projects, onChange } })

    await fireEvent.click(screen.getByRole('button', { name: 'Filter' }))
    await fireEvent.click(screen.getByRole('combobox', { name: 'Relationship: Any' }))
    await fireEvent.click(screen.getByRole('option', { name: 'Blocked by' }))

    expect(onChange).toHaveBeenCalledWith(
      { ...filters, relationships: ['blocked_by'] },
      'relationships',
    )
  })

  test('removes only the project filter from its chip', async () => {
    const onChange = vi.fn()
    const scopedFilters = {
      ...filters,
      scope: { kind: 'project' as const, project_uid: '91dc842b' },
    }
    render(IssueFilters, { props: { filters: scopedFilters, projects, onChange } })

    await fireEvent.click(screen.getByRole('button', { name: 'Clear Project filter' }))

    expect(onChange).toHaveBeenCalledWith({ ...scopedFilters, scope: { kind: 'all' } }, 'scope')
  })

  test('hides Project in a project list and Status when requested', async () => {
    render(IssueFilters, {
      props: {
        filters: { ...filters, scope: { kind: 'project', project_uid: '91dc842b' } },
        projects,
        projectView: true,
        showStatus: false,
        onChange: vi.fn(),
      },
    })

    expect(screen.queryByRole('combobox', { name: /^Status:/ })).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Filter' }))
    expect(screen.queryByRole('button', { name: /^Project:/ })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Clear Project filter' })).toBeNull()
  })

  test('keeps fast filter edits when parent state has not rerendered yet', async () => {
    const changes: KataTaskSearchFilters[] = []
    const onChange = vi.fn((next: KataTaskSearchFilters) => {
      changes.push(next)
    })

    render(IssueFilters, {
      props: {
        filters,
        projects,
        onChange,
      },
    })

    await fireEvent.input(screen.getByLabelText('Search tasks'), { target: { value: 'rent' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Filter' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Project: All projects' }))
    const projectInput = screen.getByRole('combobox', { name: 'Project' })
    await fireEvent.input(projectInput, { target: { value: 'exam' } })
    await fireEvent.mouseDown(screen.getByRole('option', { name: /example-project/ }))

    await waitFor(() => expect(changes.length).toBeGreaterThanOrEqual(2))
    expect(changes[changes.length - 1]).toMatchObject({
      query: 'rent',
      scope: { kind: 'project', project_uid: '91dc842b' },
    })
  })

  test.each([
    ['Search tasks', 'query'],
    ['Owner', 'owner'],
    ['Label', 'label'],
  ] as const)('keeps a trailing space when the route acknowledges %s', async (name, field) => {
    const onChange = vi.fn()
    const { rerender } = render(IssueFilters, { props: { filters, projects, onChange } })
    if (name !== 'Search tasks') {
      await fireEvent.click(screen.getByRole('button', { name: 'Filter' }))
    }
    const input = screen.getByLabelText<HTMLInputElement>(name)
    await fireEvent.input(input, { target: { value: 'Alice ' } })
    await rerender({ filters: { ...filters, [field]: 'Alice', status: 'ready' } })
    expect(input.value).toBe('Alice ')
    await fireEvent.input(input, { target: { value: 'Alice Smith' } })
    expect(onChange).toHaveBeenLastCalledWith(
      { ...filters, [field]: 'Alice Smith', status: 'ready' },
      field,
    )
    await rerender({ filters: { ...filters, [field]: 'other' } })
    expect(input.value).toBe('other')
  })
})

const projects: KataProjectSummary[] = [
  {
    id: 1,
    uid: '38b7ca62',
    name: 'example-workspace',
    open_count: 4,
    metadata: {},
  },
  {
    id: 2,
    uid: '91dc842b',
    name: 'example-project',
    open_count: 2,
    metadata: {},
  },
]

test('does not match typed words against hidden project UIDs', async () => {
  const onChange = vi.fn()
  const sprints = ['sprint 01', 'sprint 02'].map((name, index) => ({
    ...projects[0]!,
    id: index + 1,
    uid: `01HZY3V7Q8K2M4N6P9R1T5W7X${index}`,
    name,
    open_count: 3,
  }))
  render(IssueFilters, { props: { filters, projects: sprints, onChange } })

  await fireEvent.click(screen.getByRole('button', { name: 'Filter' }))
  await fireEvent.click(screen.getByRole('button', { name: 'Project: All projects' }))
  const input = screen.getByRole('combobox', { name: 'Project' })
  await fireEvent.input(input, { target: { value: 'sprint 01' } })
  expect(screen.queryByRole('option', { name: /sprint 02/ })).toBeNull()
  await fireEvent.keyDown(input, { key: 'Enter' })

  expect(onChange).toHaveBeenCalledWith(
    { ...filters, scope: { kind: 'project', project_uid: sprints[0]!.uid } },
    'scope',
  )
})

// Typing previews results; only Enter submits a search.
test('submits the trimmed search on Enter', async () => {
  const onSubmitSearch = vi.fn()
  render(IssueFilters, { props: { filters, projects, onChange: vi.fn(), onSubmitSearch } })
  const input = screen.getByLabelText('Search tasks')
  await fireEvent.input(input, { target: { value: '  missing  ' } })
  expect(onSubmitSearch).not.toHaveBeenCalled()
  await fireEvent.keyDown(input, { key: 'Enter', isComposing: true })
  expect(onSubmitSearch).not.toHaveBeenCalled()
  await fireEvent.keyDown(input, { key: 'Enter' })
  expect(onSubmitSearch).toHaveBeenCalledExactlyOnceWith('missing')
})
