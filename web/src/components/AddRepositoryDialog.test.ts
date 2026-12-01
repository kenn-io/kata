import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import AddRepositoryDialog from './AddRepositoryDialog.svelte'
import type { UIFoldersResponseBody } from '../lib/api/generated'

const folders: Record<string, UIFoldersResponseBody> = {
  '/example/workspace': {
    path: '/example/workspace',
    parent: '/example',
    folders: [{ name: 'example-repo', path: '/example/workspace/repo' }],
  },
  '/example/workspace/repo': {
    path: '/example/workspace/repo',
    parent: '/example/workspace',
    folders: [],
  },
  '/example': {
    path: '/example',
    parent: '/',
    folders: [{ name: 'user', path: '/example/workspace' }],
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
function setup(onLink = vi.fn(async () => {})) {
  const onListFolders = vi.fn(async (path?: string) => folders[path ?? '/example/workspace']!)
  render(AddRepositoryDialog, {
    props: { open: true, projects, onListFolders, onLink, onClose: vi.fn() },
  })
  return { onListFolders, onLink }
}
describe('AddRepositoryDialog', () => {
  it('requires an explicit folder choice before linking', async () => {
    const { onLink } = setup()
    await screen.findByRole('button', { name: 'example-repo' })
    const link = screen.getByRole('button', { name: 'Link' }) as HTMLButtonElement
    expect(link.disabled).toBe(true)
    await fireEvent.keyDown(screen.getByRole('combobox', { name: 'Project' }), { key: 'Enter' })
    expect(onLink).not.toHaveBeenCalled()
    await fireEvent.click(screen.getByRole('button', { name: 'example-repo' }))
    await waitFor(() => expect(link.disabled).toBe(false))
    await fireEvent.click(link)
    expect(onLink).toHaveBeenCalledWith('/example/workspace/repo', undefined)
  })
  it('browses folders and goes up', async () => {
    const { onListFolders } = setup()
    await screen.findByRole('button', { name: 'example-repo' })
    await fireEvent.click(
      within(screen.getByRole('list', { name: 'Folders' })).getByRole('button', {
        name: 'example-repo',
      }),
    )
    await waitFor(() => expect(onListFolders).toHaveBeenLastCalledWith('/example/workspace/repo'))
    await fireEvent.click(screen.getByRole('button', { name: 'Up' }))
    await waitFor(() => expect(onListFolders).toHaveBeenLastCalledWith('/example/workspace'))
  })
  it('links the typed path without needing Enter', async () => {
    const { onLink } = setup()
    await screen.findByRole('button', { name: 'example-repo' })
    await fireEvent.input(screen.getByRole('textbox', { name: 'Folder path' }), {
      target: { value: '/other/repo' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Link' }))
    expect(onLink).toHaveBeenCalledWith('/other/repo', undefined)
  })
  it('links with the optional project name', async () => {
    const { onLink } = setup()
    await screen.findByRole('button', { name: 'example-repo' })
    await fireEvent.click(screen.getByRole('button', { name: 'example-repo' }))
    const name = screen.getByRole('combobox', { name: 'Project' })
    expect(name.getAttribute('placeholder')).toBe('Project name (optional)')
    await fireEvent.input(name, { target: { value: 'Inbox' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Link' }))
    expect(onLink).toHaveBeenCalledWith('/example/workspace/repo', 'Inbox')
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
