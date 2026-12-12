import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte'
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
  '/example/hidden': {
    path: '/example/hidden',
    parent: '/example',
    folders: [
      { name: 'example-repo', path: '/example/hidden/example-repo' },
      { name: '.git', path: '/example/hidden/.git' },
      { name: '.cache', path: '/example/hidden/.cache' },
    ],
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
    const { onLink, onListFolders } = setup()
    await screen.findByRole('button', { name: 'example-repo' })
    const link = screen.getByRole('button', { name: 'Link' })
    expect(link.hasAttribute('disabled')).toBe(true)
    await fireEvent.keyDown(screen.getByRole('combobox', { name: 'Project' }), { key: 'Enter' })
    expect(onLink).not.toHaveBeenCalled()
    await fireEvent.click(screen.getByRole('button', { name: 'example-repo' }))
    await waitFor(() =>
      expect(onListFolders).toHaveBeenLastCalledWith('/example/workspace/example-repo'),
    )
    await fireEvent.click(screen.getByRole('button', { name: 'Up' }))
    await waitFor(() => expect(onListFolders).toHaveBeenLastCalledWith('/example/workspace'))
    await fireEvent.click(screen.getByRole('button', { name: 'example-repo' }))
    await waitFor(() => expect(link.hasAttribute('disabled')).toBe(false))
    await fireEvent.click(link)
    expect(onLink).toHaveBeenCalledWith('/example/workspace/example-repo', undefined)
    const name = screen.getByRole('combobox', { name: 'Project' })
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
  it.each([
    ['"C:\\code\\webshop"', 'C:\\code\\webshop'],
    ['""', '""'],
    ['"C:\\a" "C:\\b"', '"C:\\a" "C:\\b"'],
  ])('opens and links %s as %s', async (typed, expected) => {
    const onListFolders = vi.fn(
      async (path?: string): Promise<UIFoldersResponseBody> =>
        folders[path ?? '/example/workspace'] ?? { path: path ?? '', folders: [] },
    )
    const { onLink } = setup(undefined, onListFolders)
    await screen.findByRole('button', { name: 'example-repo' })
    const input = screen.getByRole('textbox', { name: 'Folder path' })
    await fireEvent.input(input, { target: { value: typed } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(onListFolders).toHaveBeenLastCalledWith(expected))
    await fireEvent.input(input, { target: { value: typed } })
    await fireEvent.click(screen.getByRole('button', { name: 'Link' }))
    await waitFor(() => expect(onLink).toHaveBeenCalledWith(expected, undefined))
  })
  it('hides dot-folders until Show hidden is ticked, and keeps it ticked after reopening', async () => {
    const onListFolders = vi.fn(async () => folders['/example/hidden']!)
    const { rerender } = render(AddRepositoryDialog, {
      props: {
        open: true,
        projects,
        onListFolders,
        onLink: vi.fn(async () => {}),
        onClose: vi.fn(),
      },
    })
    await screen.findByRole('button', { name: 'example-repo' })
    expect(screen.queryByRole('button', { name: '.git' })).toBeNull()
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Show hidden (2)' }))
    expect(screen.getByRole('button', { name: '.git' })).toBeTruthy()

    await rerender({ open: false })
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    await rerender({ open: true })
    await screen.findByRole('button', { name: 'example-repo' })

    expect(screen.getByRole<HTMLInputElement>('checkbox', { name: /^Show hidden/ }).checked).toBe(
      true,
    )
  })
  it('rewrites a typed home path to the folder it resolves to', async () => {
    const onListFolders = vi.fn(
      async (path?: string): Promise<UIFoldersResponseBody> =>
        path === '~/code/kata'
          ? { path: '/example/code/kata', folders: [] }
          : folders[path ?? '/example/workspace']!,
    )
    setup(undefined, onListFolders)
    await screen.findByRole('button', { name: 'example-repo' })
    const input = screen.getByRole('textbox', { name: 'Folder path' })
    await fireEvent.input(input, { target: { value: '~/code/kata' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect((input as HTMLInputElement).value).toBe('/example/code/kata'))
  })
  it('refreshes the home folder when Refresh is pressed during the first load', async () => {
    const initial = new Promise<UIFoldersResponseBody>(() => {})
    const { onListFolders } = setup(
      undefined,
      vi.fn(() => initial),
    )
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    expect(onListFolders).toHaveBeenCalledTimes(2)
    expect(onListFolders).toHaveBeenLastCalledWith(undefined)
  })
  it('disables the browser while linking', async () => {
    const { onLink } = setup(vi.fn(() => new Promise<void>(() => {})))
    await screen.findByRole('button', { name: 'example-repo' })
    await fireEvent.click(screen.getByRole('button', { name: 'example-repo' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Link' }))
    await waitFor(() => expect(onLink).toHaveBeenCalled())
    await waitFor(() =>
      expect(screen.getByRole('textbox', { name: 'Folder path' }).matches(':disabled')).toBe(true),
    )
    expect(screen.getByRole('button', { name: 'Refresh' }).matches(':disabled')).toBe(true)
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
  it('does not fill the home folder or enable Link after clearing the path during initial load', async () => {
    let resolveInitial!: (value: UIFoldersResponseBody) => void
    const initial = new Promise<UIFoldersResponseBody>((resolve) => (resolveInitial = resolve))
    setup(
      undefined,
      vi.fn(() => initial),
    )
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Folder path' })
    await fireEvent.input(input, { target: { value: '/example/workspace/example-repo' } })
    await fireEvent.input(input, { target: { value: '' } })
    resolveInitial(folders['/example/workspace']!)
    await screen.findByRole('button', { name: 'example-repo' })
    expect(input.value).toBe('')
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Link' }).disabled).toBe(true)
  })
  it('enables Link after Refresh on the home folder, and replaces typed text with the shown path', async () => {
    const { onLink, onListFolders } = setup()
    await screen.findByRole('button', { name: 'example-repo' })
    const link = screen.getByRole<HTMLButtonElement>('button', { name: 'Link' })
    expect(link.disabled).toBe(true)
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    await waitFor(() => expect(link.disabled).toBe(false))
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Folder path' })
    await fireEvent.input(input, { target: { value: '/other/repo' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    await waitFor(() => expect(onListFolders).toHaveBeenCalledTimes(3))
    await waitFor(() => expect(input.value).toBe('/example/workspace'))
    await fireEvent.click(link)
    expect(onLink).toHaveBeenCalledWith('/example/workspace', undefined)
  })
  it('retries a selected folder on Refresh after a transient failure and links it', async () => {
    const target = '/example/workspace/example-repo'
    let failures = 1
    const onListFolders = vi.fn(async (path?: string): Promise<UIFoldersResponseBody> => {
      if (path === target && failures-- > 0) throw new Error('Temporarily unavailable.')
      return folders[path ?? '/example/workspace'] ?? { path: path ?? '', folders: [] }
    })
    const { onLink } = setup(undefined, onListFolders)
    await fireEvent.click(await screen.findByRole('button', { name: 'example-repo' }))
    expect((await screen.findByRole('alert')).textContent).toBe('Temporarily unavailable.')
    expect(screen.queryByRole('button', { name: 'example-repo' })).toBeNull()
    expect(screen.queryByText('No folders here.')).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    await waitFor(() => expect(onListFolders).toHaveBeenLastCalledWith(target))
    await waitFor(() => expect(screen.queryByRole('alert')).toBeNull())
    await fireEvent.click(screen.getByRole('button', { name: 'Link' }))
    await waitFor(() => expect(onLink).toHaveBeenCalledWith(target, undefined))
  })
  it('keeps Up enabled and hides old folders after a failed folder open', async () => {
    const target = '/example/workspace/example-repo'
    const onListFolders = vi.fn(async (path?: string): Promise<UIFoldersResponseBody> => {
      if (path === target) throw new Error('Temporarily unavailable.')
      return folders[path ?? '/example/workspace']!
    })
    setup(undefined, onListFolders)
    await fireEvent.click(await screen.findByRole('button', { name: 'example-repo' }))
    await screen.findByRole('alert')
    expect(screen.queryByRole('button', { name: 'example-repo' })).toBeNull()
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Up' }).disabled).toBe(false)
    await fireEvent.click(screen.getByRole('button', { name: 'Up' }))
    await waitFor(() => expect(onListFolders).toHaveBeenLastCalledWith('/example'))
  })
  it('returns to the old folder when Refresh is pressed while another opens', async () => {
    const target = '/example/workspace/example-repo'
    let resolveTarget!: (value: UIFoldersResponseBody) => void
    const onListFolders = vi.fn((path?: string): Promise<UIFoldersResponseBody> => {
      if (path === target)
        return new Promise<UIFoldersResponseBody>((resolve) => (resolveTarget = resolve))
      return Promise.resolve(folders[path ?? '/example/workspace']!)
    })
    setup(undefined, onListFolders)
    await fireEvent.click(await screen.findByRole('button', { name: 'example-repo' }))
    await waitFor(() => expect(onListFolders).toHaveBeenLastCalledWith(target))
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    resolveTarget(folders[target]!)
    await new Promise((resolve) => setTimeout(resolve))
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Folder path' })
    expect(input.value).toBe('/example/workspace')
    expect(await screen.findByRole('button', { name: 'example-repo' })).toBeTruthy()
  })
  it('browses the displayed parent path when it is entered while a child folder opens', async () => {
    const parent = '/example/workspace'
    const target = '/example/workspace/example-repo'
    let resolveTarget!: (value: UIFoldersResponseBody) => void
    const onListFolders = vi.fn((path?: string): Promise<UIFoldersResponseBody> => {
      if (path === target)
        return new Promise<UIFoldersResponseBody>((resolve) => (resolveTarget = resolve))
      return Promise.resolve(folders[path ?? parent]!)
    })
    setup(undefined, onListFolders)
    await fireEvent.click(await screen.findByRole('button', { name: 'example-repo' }))
    await waitFor(() => expect(onListFolders).toHaveBeenLastCalledWith(target))
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Folder path' })
    await fireEvent.input(input, { target: { value: parent } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    resolveTarget(folders[target]!)
    await new Promise((resolve) => setTimeout(resolve))
    expect(onListFolders).toHaveBeenLastCalledWith(parent)
    expect(input.value).toBe(parent)
    expect(await screen.findByRole('button', { name: 'example-repo' })).toBeTruthy()
    expect(screen.queryByText('No folders here.')).toBeNull()
  })
  it('lets Refresh work in a reopened dialog while an old navigation is still pending', async () => {
    const target = '/example/workspace/example-repo'
    const onListFolders = vi.fn((path?: string): Promise<UIFoldersResponseBody> => {
      if (path === target) return new Promise<UIFoldersResponseBody>(() => {})
      return Promise.resolve(folders[path ?? '/example/workspace']!)
    })
    const { rerender } = render(AddRepositoryDialog, {
      props: {
        open: true,
        projects,
        onListFolders,
        onLink: vi.fn(async () => {}),
        onClose: vi.fn(),
      },
    })
    await fireEvent.click(await screen.findByRole('button', { name: 'example-repo' }))
    await waitFor(() => expect(onListFolders).toHaveBeenLastCalledWith(target))
    await rerender({ open: false })
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    await rerender({ open: true })
    await screen.findByRole('button', { name: 'example-repo' })
    const calls = onListFolders.mock.calls.length
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    await waitFor(() => expect(onListFolders.mock.calls.length).toBe(calls + 1))
    expect(onListFolders).toHaveBeenLastCalledWith('/example/workspace')
  })
  it('chooses the initially shown path on Enter in the path input, but not on Show hidden', async () => {
    const { onLink } = setup(
      undefined,
      vi.fn(async () => folders['/example/hidden']!),
    )
    await screen.findByRole('button', { name: 'example-repo' })
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Folder path' })
    await waitFor(() => expect(input.value).toBe('/example/hidden'))
    const link = screen.getByRole<HTMLButtonElement>('button', { name: 'Link' })
    expect(link.disabled).toBe(true)
    await fireEvent.keyDown(screen.getByRole('checkbox', { name: /^Show hidden/ }), {
      key: 'Enter',
    })
    expect(link.disabled).toBe(true)
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(link.disabled).toBe(false))
    await fireEvent.click(link)
    await waitFor(() => expect(onLink).toHaveBeenCalledWith('/example/hidden', undefined))
  })
  it('says nothing about folders until the listing arrives, then "Only hidden folders here." for hidden-only', async () => {
    let resolveInitial!: (value: UIFoldersResponseBody) => void
    const initial = new Promise<UIFoldersResponseBody>((resolve) => (resolveInitial = resolve))
    setup(
      undefined,
      vi.fn(() => initial),
    )
    expect(screen.queryByText('No folders here.')).toBeNull()
    expect(screen.queryByText('Only hidden folders here.')).toBeNull()
    resolveInitial({
      path: '/example/dots',
      parent: '/example',
      folders: [{ name: '.git', path: '/example/dots/.git' }],
    })
    expect(await screen.findByText('Only hidden folders here.')).toBeTruthy()
    expect(screen.queryByText('No folders here.')).toBeNull()
  })
})
