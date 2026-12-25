import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'

import QuickCapture from './QuickCapture.svelte'

const taskHref = (uid: string) => `/kata?issue=${uid}`

describe('QuickCapture', () => {
  afterEach(cleanup)

  it('captures a trimmed inline title and deduplicates the mutation alert', async () => {
    const onSubmit = vi.fn().mockRejectedValue(new Error('Server unavailable'))
    const view = render(QuickCapture, {
      props: {
        open: true,
        inline: true,
        onClose: vi.fn(),
        onSubmit,
        taskHref,
        onOpenIssue: vi.fn(),
      },
    })
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(screen.queryByRole('button', { name: 'Add' })).toBeNull()
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: '  Renew passport  ' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    expect((await screen.findByRole('alert')).textContent).toBe('Server unavailable')
    expect(onSubmit).toHaveBeenCalledWith('Renew passport')
    await view.rerender({ mutationMessage: 'Server unavailable' })
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('selects the only project without an Inbox and keeps an explicit pick when the list shrinks', async () => {
    const onSubmit = vi.fn().mockResolvedValue(undefined)
    const projects = [
      { uid: 'a', name: 'Alpha' },
      { uid: 'b', name: 'Beta' },
    ]
    const view = render(QuickCapture, {
      props: {
        open: true,
        defaultProjectUID: 'gone',
        projects: [{ uid: 'a', name: 'Alpha' }],
        onClose: vi.fn(),
        onSubmit,
        taskHref,
        onOpenIssue: vi.fn(),
      },
    })
    expect(screen.getByRole('combobox', { name: 'Project: Alpha' })).toBeTruthy()
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Draft task' },
    })
    const add = screen.getByRole<HTMLButtonElement>('button', { name: 'Add' })
    expect(add.disabled).toBe(false)
    await fireEvent.click(add)
    expect(onSubmit).toHaveBeenCalledWith('Draft task', 'a')
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Draft task' },
    })
    await view.rerender({ projects })
    await fireEvent.click(screen.getByRole('combobox', { name: 'Project: Choose a project' }))
    await fireEvent.click(screen.getByRole('option', { name: 'Beta' }))
    // The parent binds the pick, so it hands it back with each update.
    await view.rerender({ projects: [{ uid: 'a', name: 'Alpha' }], projectUID: 'b' })
    expect(screen.getByRole('combobox', { name: 'Project: Choose a project' })).toBeTruthy()
    expect(add.disabled).toBe(true)
  })

  it('never moves a task to another project when the picked one goes away', async () => {
    const onSubmit = vi.fn().mockResolvedValue(undefined)
    const alpha = { uid: 'a', name: 'Alpha' }
    const view = render(QuickCapture, {
      props: {
        open: true,
        defaultProjectUID: 'a',
        projects: [alpha, { uid: 'b', name: 'Beta' }],
        onClose: vi.fn(),
        onSubmit,
        taskHref,
        onOpenIssue: vi.fn(),
      },
    })
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Draft task' },
    })
    await fireEvent.click(screen.getByRole('combobox', { name: 'Project: Alpha' }))
    await fireEvent.click(screen.getByRole('option', { name: 'Beta' }))

    // The parent binds the pick, so it hands it back with each update.
    await view.rerender({ projects: [alpha], projectUID: 'b' })

    expect(screen.getByRole('combobox', { name: 'Project: Choose a project' })).toBeTruthy()
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Add' }).disabled).toBe(true)
  })

  it('selects a project and falls back to the Inbox', async () => {
    const onSubmit = vi.fn().mockResolvedValue(undefined)
    const view = render(QuickCapture, {
      props: {
        open: true,
        projects: [
          { uid: 'a', name: 'Alpha' },
          { uid: 'b', name: 'Beta' },
        ],
        onClose: vi.fn(),
        onSubmit,
        taskHref,
        onOpenIssue: vi.fn(),
      },
    })
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Draft task' },
    })
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Add' }).disabled).toBe(true)
    await view.rerender({ defaultProjectUID: 'a' })
    await fireEvent.click(screen.getByRole('combobox', { name: 'Project: Alpha' }))
    await fireEvent.click(screen.getByRole('option', { name: 'Beta' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    expect(onSubmit).toHaveBeenCalledWith('Draft task', 'b')
    await view.rerender({ open: false })
    await view.rerender({ open: true })
    expect(screen.getByRole('combobox', { name: 'Project: Alpha' })).toBeTruthy()
    await view.rerender({ defaultProjectUID: 'b' })
    expect(screen.getByRole('combobox', { name: 'Project: Beta' })).toBeTruthy()
    await view.rerender({ defaultProjectUID: 'a' })
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Draft task' },
    })
    await fireEvent.click(screen.getByRole('combobox', { name: 'Project: Alpha' }))
    await fireEvent.click(screen.getByRole('option', { name: 'Beta' }))
    await view.rerender({ projects: [{ uid: 'a', name: 'Alpha' }] })
    expect(screen.getByRole('combobox', { name: 'Project: Alpha' })).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    expect(onSubmit).toHaveBeenLastCalledWith('Draft task', 'a')
  })

  it('keeps the draft and shows the error when capture fails', async () => {
    const onClose = vi.fn()
    const onSubmit = vi.fn().mockRejectedValue(new Error('Server unavailable'))
    render(QuickCapture, {
      props: { open: true, onClose, onSubmit, taskHref, onOpenIssue: vi.fn() },
    })
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Draft task' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))

    expect((await screen.findByRole('alert')).textContent).toBe('Server unavailable')
    expect(input.value).toBe('Draft task')
    expect(onSubmit).toHaveBeenCalledWith('Draft task')
    expect(onClose).not.toHaveBeenCalled()
  })

  it('warns about matching tasks, opens one, and adds on a second Add', async () => {
    const onClose = vi.fn()
    const onOpenIssue = vi.fn()
    const candidates = [
      { uid: 'u1', short_id: 'k-1', title: 'Buy milk' },
      { uid: 'u2', short_id: 'k-2', title: 'Buy milk and eggs' },
    ]
    const onSubmit = vi
      .fn()
      .mockRejectedValueOnce(Object.assign(new Error('2 existing issues match'), { candidates }))
      .mockResolvedValue(undefined)
    render(QuickCapture, { props: { open: true, onClose, onSubmit, taskHref, onOpenIssue } })
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Buy milk' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))

    expect((await screen.findByRole('status')).textContent).toContain('Matches 2 existing tasks')
    expect(screen.queryByRole('button', { name: 'Add anyway' })).toBeNull()
    expect(onSubmit).toHaveBeenCalledTimes(1)
    expect(onSubmit).toHaveBeenLastCalledWith('Buy milk')
    expect(screen.queryByRole('alert')).toBeNull()
    const first = screen.getByRole<HTMLAnchorElement>('link', { name: /k-1\s+Buy milk$/ })
    expect(first.getAttribute('href')).toBe('/kata?issue=u1')
    expect(screen.getByRole('link', { name: /k-2\s+Buy milk and eggs/ })).toBeTruthy()
    // jsdom can't navigate; a modified click only has to stay with the browser.
    first.addEventListener('click', (event) => event.preventDefault(), { once: true })
    await fireEvent.click(first, { ctrlKey: true })
    expect(onOpenIssue).not.toHaveBeenCalled()
    await fireEvent.click(first)
    expect(onOpenIssue).toHaveBeenCalledWith('u1')

    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    await waitFor(() => expect(onClose).toHaveBeenCalled())
    expect(onSubmit).toHaveBeenLastCalledWith('Buy milk', undefined, true)
  })

  it('keeps the matches warning after a failed second Add so one click retries', async () => {
    const onClose = vi.fn()
    const candidates = [{ uid: 'u1', short_id: 'k-1', title: 'Buy milk' }]
    const onSubmit = vi
      .fn()
      .mockRejectedValueOnce(Object.assign(new Error('1 existing issue matches'), { candidates }))
      .mockRejectedValueOnce(new Error('Server unavailable'))
      .mockResolvedValue(undefined)
    render(QuickCapture, {
      props: { open: true, onClose, onSubmit, taskHref, onOpenIssue: vi.fn() },
    })
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Buy milk' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    await screen.findByRole('status')
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    expect((await screen.findByRole('alert')).textContent).toBe('Server unavailable')
    expect(screen.getByRole('status').textContent).toContain('Matches 1 existing task')

    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    await waitFor(() => expect(onClose).toHaveBeenCalled())
    expect(onSubmit).toHaveBeenCalledTimes(3)
    expect(onSubmit).toHaveBeenLastCalledWith('Buy milk', undefined, true)
  })

  it('keeps the matches warning while the project list is briefly unavailable', async () => {
    const candidates = [{ uid: 'u1', short_id: 'k-1', title: 'Buy milk' }]
    const alpha = [
      { uid: 'a', name: 'Alpha' },
      { uid: 'b', name: 'Beta' },
    ]
    const onSubmit = vi
      .fn()
      .mockRejectedValueOnce(Object.assign(new Error('1 existing issue matches'), { candidates }))
      .mockRejectedValueOnce(new Error('Server unavailable'))
      .mockResolvedValue(undefined)
    const view = render(QuickCapture, {
      props: {
        open: true,
        projects: alpha,
        defaultProjectUID: 'a',
        onClose: vi.fn(),
        onSubmit,
        taskHref,
        onOpenIssue: vi.fn(),
      },
    })
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Buy milk' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    await screen.findByRole('status')
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    await screen.findByRole('alert')

    await view.rerender({ projects: undefined })
    await view.rerender({ projects: alpha })
    expect(screen.getByRole('status').textContent).toContain('Matches 1 existing task')
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(3))
    expect(onSubmit).toHaveBeenLastCalledWith('Buy milk', 'a', true)
  })

  it('drops the matches when the title or project changes', async () => {
    const candidates = [{ uid: 'u1', short_id: 'k-1', title: 'Buy milk' }]
    const onSubmit = vi
      .fn()
      .mockRejectedValue(Object.assign(new Error('1 existing issue matches'), { candidates }))
    render(QuickCapture, {
      props: {
        open: true,
        projects: [
          { uid: 'a', name: 'Alpha' },
          { uid: 'b', name: 'Beta' },
        ],
        defaultProjectUID: 'a',
        onClose: vi.fn(),
        onSubmit,
        taskHref,
        onOpenIssue: vi.fn(),
      },
    })
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Buy milk' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    expect((await screen.findByRole('status')).textContent).toContain('Matches 1 existing task')

    await fireEvent.input(input, { target: { value: 'Buy bread' } })
    await waitFor(() => expect(screen.queryByRole('status')).toBeNull())
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    expect(await screen.findByRole('status')).toBeTruthy()
    expect(onSubmit).toHaveBeenLastCalledWith('Buy bread', 'a')
    await fireEvent.click(screen.getByRole('combobox', { name: 'Project: Alpha' }))
    await fireEvent.click(screen.getByRole('option', { name: 'Beta' }))
    await waitFor(() => expect(screen.queryByRole('status')).toBeNull())
  })

  it('binds the matches to the project the Add was sent for when the default changes meanwhile', async () => {
    const candidates = [{ uid: 'u1', short_id: 'k-1', title: 'Buy milk' }]
    let reject: (reason: unknown) => void = () => {}
    const onSubmit = vi
      .fn()
      .mockReturnValueOnce(new Promise<void>((_, rej) => (reject = rej)))
      .mockResolvedValue(undefined)
    const view = render(QuickCapture, {
      props: {
        open: true,
        projects: [
          { uid: 'a', name: 'Alpha' },
          { uid: 'b', name: 'Beta' },
        ],
        defaultProjectUID: 'a',
        onClose: vi.fn(),
        onSubmit,
        taskHref,
        onOpenIssue: vi.fn(),
      },
    })
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Buy milk' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    expect(onSubmit).toHaveBeenLastCalledWith('Buy milk', 'a')
    await view.rerender({ defaultProjectUID: 'b' })
    reject(Object.assign(new Error('1 existing issue matches'), { candidates }))
    await waitFor(() =>
      expect(
        screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' }).disabled,
      ).toBe(false),
    )
    expect(screen.queryByRole('status')).toBeNull()

    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    expect(onSubmit).toHaveBeenCalledTimes(2)
    expect(onSubmit).toHaveBeenLastCalledWith('Buy milk', 'b')
  })

  it('uses shared Kit UI actions', () => {
    render(QuickCapture, {
      props: {
        open: true,
        onClose: vi.fn(),
        onSubmit: vi.fn(),
        taskHref,
        onOpenIssue: vi.fn(),
      },
    })

    expect(screen.getByRole('button', { name: 'Cancel' }).classList).toContain('kit-button')
    expect(screen.getByRole('button', { name: 'Add' }).classList).toContain('kit-button')
  })

  it('focuses the task title when an opening refresh finishes', async () => {
    const view = render(QuickCapture, {
      props: {
        open: true,
        disabled: true,
        onClose: vi.fn(),
        onSubmit: vi.fn(),
        taskHref,
        onOpenIssue: vi.fn(),
      },
    })
    screen.getByRole('button', { name: 'Cancel' }).focus()
    await view.rerender({ disabled: false })
    await waitFor(() =>
      expect(document.activeElement).toBe(screen.getByRole('textbox', { name: 'Quick capture' })),
    )
  })

  it('keeps a task draft after authentication renews', async () => {
    const view = render(QuickCapture, {
      props: {
        open: true,
        draftFenceGeneration: 0,
        onClose: vi.fn(),
        onSubmit: vi.fn(),
        taskHref,
        onOpenIssue: vi.fn(),
      },
    })
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Old authority task' },
    })

    await view.rerender({ draftFenceGeneration: 1 })

    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' }).value).toBe(
      'Old authority task',
    )
  })
})
