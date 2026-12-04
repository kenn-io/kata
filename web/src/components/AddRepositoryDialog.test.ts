import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import AddRepositoryDialog from './AddRepositoryDialog.svelte'
import type { UIFoldersResponseBody } from '../lib/api/generated'

const folders: Record<string, UIFoldersResponseBody> = {
  '/example/workspace': {
    path: '/example/workspace',
    parent: '/example',
    folders: [{ name: 'example-repo', path: '/example/workspace/example-repo' }],
  },
  '/example/workspace/example-repo': {
    path: '/example/workspace/example-repo',
    parent: '/example/workspace',
    folders: [],
  },
}
const projects = [
  {
    id: 1,
    uid: 'project-inbox',
    name: 'Inbox',
    metadata: { role: 'inbox' },
    open_count: 0,
    revision: 1,
    created_at: '2026-06-01T12:00:00Z',
  },
]

afterEach(() => cleanup())
function setup(
  onLink = vi.fn(async () => {}),
  onListFolders = vi.fn(
    async (path?: string): Promise<UIFoldersResponseBody> => folders[path ?? '/example/workspace']!,
  ),
) {
  render(AddRepositoryDialog, {
    props: { open: true, projects, onListFolders, onLink, onClose: vi.fn() },
  })
  return { onListFolders, onLink }
}
describe('AddRepositoryDialog', () => {
  it('requires an explicit folder choice before linking', async () => {
    const { onLink } = setup()
    await screen.findByRole('button', { name: 'example-repo' })
    const link = screen.getByRole('button', { name: 'Link' })
    expect(link.hasAttribute('disabled')).toBe(true)
    await fireEvent.keyDown(screen.getByRole('combobox', { name: 'Project' }), { key: 'Enter' })
    expect(onLink).not.toHaveBeenCalled()
    await fireEvent.click(screen.getByRole('button', { name: 'example-repo' }))
    await waitFor(() => expect(link.hasAttribute('disabled')).toBe(false))
    await fireEvent.click(link)
    expect(onLink).toHaveBeenCalledWith('/example/workspace/example-repo', undefined)
    const name = screen.getByRole('combobox', { name: 'Project' })
    expect(name.getAttribute('placeholder')).toBe('Project name')
    expect(screen.getByText('Optional when Kata can infer a project name.')).toBeTruthy()
    await fireEvent.input(name, { target: { value: 'Inbox' } })
    await fireEvent.click(link)
    expect(onLink).toHaveBeenLastCalledWith('/example/workspace/example-repo', 'Inbox')
    await fireEvent.input(screen.getByRole('textbox', { name: 'Folder path' }), {
      target: { value: '/other/repo' },
    })
    await fireEvent.input(name, { target: { value: '' } })
    await fireEvent.click(link)
    expect(onLink).toHaveBeenLastCalledWith('/other/repo', undefined)
  })
  it('browses folders and goes up', async () => {
    const { onListFolders } = setup()
    await screen.findByRole('button', { name: 'example-repo' })
    await fireEvent.click(
      within(screen.getByRole('list', { name: 'Folders' })).getByRole('button', {
        name: 'example-repo',
      }),
    )
    await waitFor(() =>
      expect(onListFolders).toHaveBeenLastCalledWith('/example/workspace/example-repo'),
    )
    await fireEvent.click(screen.getByRole('button', { name: 'Up' }))
    await waitFor(() => expect(onListFolders).toHaveBeenLastCalledWith('/example/workspace'))
  })
  it('resolves a home-relative path before linking', async () => {
    const onListFolders = vi.fn(
      async (path?: string): Promise<UIFoldersResponseBody> =>
        path === '~/example-repo'
          ? { path: '/example/workspace/example-repo', folders: [] }
          : folders[path ?? '/example/workspace']!,
    )
    const { onLink } = setup(undefined, onListFolders)
    await screen.findByRole('button', { name: 'example-repo' })
    await fireEvent.input(screen.getByRole('textbox', { name: 'Folder path' }), {
      target: { value: '~/example-repo' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Link' }))
    await waitFor(() =>
      expect(onLink).toHaveBeenCalledWith('/example/workspace/example-repo', undefined),
    )
  })
  it('keeps an error in the dialog', async () => {
    setup(
      vi.fn(async () => {
        throw new Error('Could not link this repository.')
      }),
    )
    await screen.findByRole('button', { name: 'example-repo' })
    await fireEvent.click(screen.getByRole('button', { name: 'example-repo' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Link' }))
    expect((await screen.findByRole('alert')).textContent).toBe('Could not link this repository.')
  })
})
