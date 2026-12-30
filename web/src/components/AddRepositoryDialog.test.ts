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
  it('keeps the path and name after Escape until they are discarded or linked', async () => {
    const onListFolders = vi.fn(async (path?: string) => folders[path ?? '/example/workspace']!)
    const onClose = vi.fn()
    const props = { open: true, projects, onListFolders, onLink: vi.fn(async () => {}), onClose }
    const view = render(AddRepositoryDialog, { props })
    const path = () => screen.getByRole<HTMLInputElement>('textbox', { name: 'Folder path' })
    const name = () => screen.getByRole<HTMLInputElement>('combobox', { name: 'Project' })
    const reopen = async () => {
      await view.rerender({ open: false })
      await view.rerender({ open: true })
    }
    const type = async () => {
      await fireEvent.input(path(), { target: { value: '/example/workspace/example-repo' } })
      await fireEvent.input(name(), { target: { value: 'example-project' } })
    }
    await waitFor(() => expect(path().value).toBe('/example/workspace'))
    expect(screen.queryByRole('button', { name: 'Discard' })).toBeNull()

    await type()
    await fireEvent.keyDown(name(), { key: 'Escape' })
    expect(onClose).toHaveBeenCalledOnce()
    await reopen()
    expect(path().value).toBe('/example/workspace/example-repo')
    expect(name().value).toBe('example-project')

    await fireEvent.click(screen.getByRole('button', { name: 'Discard' }))
    await reopen()
    await waitFor(() => expect(path().value).toBe('/example/workspace'))
    expect(name().value).toBe('')

    await type()
    await fireEvent.click(screen.getByRole('button', { name: 'Link' }))
    await waitFor(() => expect(props.onLink).toHaveBeenCalledOnce())
    await reopen()
    await waitFor(() => expect(path().value).toBe('/example/workspace'))
    expect(name().value).toBe('')
  })

  it('keeps the hidden folder choice when reopened', async () => {
    const onListFolders = vi.fn(async () => folders['/example/hidden']!)
    const props = { open: true, projects, onListFolders, onLink: vi.fn(), onClose: vi.fn() }
    const view = render(AddRepositoryDialog, { props })
    await screen.findByRole('checkbox', { name: 'Show hidden (1)' })
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Show hidden (1)' }))
    await view.rerender({ open: false })
    await view.rerender({ open: true })
    expect(
      (await screen.findByRole<HTMLInputElement>('checkbox', { name: 'Show hidden (1)' })).checked,
    ).toBe(true)
    expect(screen.getByRole('button', { name: '.git' })).toBeTruthy()
  })
  it.each([
    [[{ name: '.git', path: '/example/.git' }], 'Only hidden folders here.'],
    [[], 'No folders here.'],
  ])('explains an empty visible folder list', async (entries, message) => {
    setup(
      undefined,
      vi.fn(async () => ({
        path: '/example',
        parent: '/',
        folders: entries,
      })),
    )
    await screen.findByText(message)
  })
  it('filters hidden folders and reveals them on request', async () => {
    setup(
      undefined,
      vi.fn(
        async (path?: string) => folders[path ?? '/example/hidden'] ?? { path: path!, folders: [] },
      ),
    )
    await screen.findByRole('button', { name: 'example-repo' })
    expect(screen.queryByRole('button', { name: '.git' })).toBeNull()
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Show hidden (1)' }))
    expect(screen.getByRole('button', { name: '.git' })).toBeTruthy()
  })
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
    const project = screen.getByRole('combobox', { name: 'Project' })
    await fireEvent.keyDown(project, { key: 'Enter', keyCode: 229 })
    expect(onLink).not.toHaveBeenCalled()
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
  it('refreshes the home folder when Refresh is pressed during the first load', async () => {
    const initial = new Promise<UIFoldersResponseBody>(() => {})
    let resolveRefresh!: (value: UIFoldersResponseBody) => void
    const refresh = new Promise<UIFoldersResponseBody>((resolve) => (resolveRefresh = resolve))
    const { onListFolders } = setup(
      undefined,
      vi.fn().mockReturnValueOnce(initial).mockReturnValueOnce(refresh),
    )
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    expect(onListFolders).toHaveBeenCalledTimes(2)
    resolveRefresh(folders['/example/workspace']!)
    await waitFor(() =>
      expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Folder path' }).value).toBe(
        '/example/workspace',
      ),
    )
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Link' }).disabled).toBe(true)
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

  it('retries with the path typed after a failed listing', async () => {
    const onListFolders = vi.fn(async (path?: string): Promise<UIFoldersResponseBody> => {
      if (onListFolders.mock.calls.length === 1) throw new Error('Home is unavailable.')
      return { path: path!, folders: [] }
    })
    setup(undefined, onListFolders)
    await screen.findByText('Home is unavailable.')
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Folder path' })
    await fireEvent.input(input, { target: { value: '/example/typed' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByText('No folders here.')).toBeTruthy()
    expect(onListFolders).toHaveBeenLastCalledWith('/example/typed')
  })

  it('hides the previous folders while retrying a failed folder', async () => {
    let attempts = 0
    const onListFolders = vi.fn((path?: string): Promise<UIFoldersResponseBody> => {
      if (path === undefined) return Promise.resolve(folders['/example/workspace']!)
      if (++attempts === 1) return Promise.reject(new Error('Folder is unavailable.'))
      return new Promise(() => {})
    })
    setup(undefined, onListFolders)
    await fireEvent.click(await screen.findByRole('button', { name: 'example-repo' }))
    await screen.findByText('Folder is unavailable.')
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    expect(onListFolders).toHaveBeenCalledTimes(3)
    expect(screen.queryByRole('button', { name: 'example-repo' })).toBeNull()
  })
})
