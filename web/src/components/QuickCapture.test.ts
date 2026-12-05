import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { tick } from 'svelte'

import QuickCapture from './QuickCapture.svelte'

describe('QuickCapture', () => {
  afterEach(cleanup)

  it('captures inline on Enter and keeps a refused draft', async () => {
    const onSubmit = vi
      .fn()
      .mockRejectedValueOnce(new Error('Server unavailable'))
      .mockResolvedValueOnce(undefined)
    render(QuickCapture, { props: { open: true, inline: true, onClose: vi.fn(), onSubmit } })
    expect(screen.queryByRole('dialog')).toBeNull()
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: '  Renew passport  ' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    expect((await screen.findByRole('alert')).textContent).toBe('Server unavailable')
    expect(input.value).toBe('  Renew passport  ')
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => expect(onSubmit).toHaveBeenLastCalledWith('Renew passport'))
  })

  it.each(['resolve', 'reject'])(
    'keeps a new draft when an old submit %ss after the fence',
    async (outcome) => {
      let finish!: () => void
      const onSubmit = vi.fn(
        () =>
          new Promise<void>((resolve, reject) => {
            finish = () => (outcome === 'resolve' ? resolve() : reject(new Error('Old failure')))
          }),
      )
      const onClose = vi.fn()
      const view = render(QuickCapture, {
        props: { open: true, inline: true, draftFenceGeneration: 0, onClose, onSubmit },
      })
      const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
      await fireEvent.input(input, { target: { value: 'Old draft' } })
      await fireEvent.keyDown(input, { key: 'Enter' })
      await view.rerender({ draftFenceGeneration: 1 })
      await fireEvent.input(input, { target: { value: 'New draft' } })
      finish()
      await tick()
      expect(input.value).toBe('New draft')
      expect(onClose).not.toHaveBeenCalled()
      expect(screen.queryByRole('alert')).toBeNull()
    },
  )

  it('keeps modal submission behavior when authority changes', async () => {
    let finish!: () => void
    const onClose = vi.fn()
    const onSubmit = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          finish = resolve
        }),
    )
    const view = render(QuickCapture, {
      props: { open: true, draftFenceGeneration: 0, onClose, onSubmit },
    })
    const input = screen.getByRole('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Old draft' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await view.rerender({ draftFenceGeneration: 1 })
    finish()
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce())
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
      },
    })
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Draft task' },
    })
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Add' }).disabled).toBe(true)
    await view.rerender({ inboxUID: 'a' })
    await fireEvent.click(screen.getByRole('combobox', { name: 'Project: Alpha' }))
    await fireEvent.click(screen.getByRole('option', { name: 'Beta' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))
    expect(onSubmit).toHaveBeenCalledWith('Draft task', 'b')
    await view.rerender({ open: false })
    await view.rerender({ open: true })
    expect(screen.getByRole('combobox', { name: 'Project: Alpha' })).toBeTruthy()
    await view.rerender({ inboxUID: 'b' })
    expect(screen.getByRole('combobox', { name: 'Project: Beta' })).toBeTruthy()
    await view.rerender({ inboxUID: 'a' })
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
    render(QuickCapture, { props: { open: true, onClose, onSubmit } })
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' })
    await fireEvent.input(input, { target: { value: 'Draft task' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))

    expect((await screen.findByRole('alert')).textContent).toBe('Server unavailable')
    expect(input.value).toBe('Draft task')
    expect(onSubmit).toHaveBeenCalledWith('Draft task')
    expect(onClose).not.toHaveBeenCalled()
  })

  it('uses shared Kit UI actions', () => {
    render(QuickCapture, {
      props: {
        open: true,
        onClose: vi.fn(),
        onSubmit: vi.fn(),
      },
    })

    expect(screen.getByRole('button', { name: 'Cancel' }).classList).toContain('kit-button')
    expect(screen.getByRole('button', { name: 'Add' }).classList).toContain('kit-button')
  })

  it('focuses the task title when an opening refresh finishes', async () => {
    const view = render(QuickCapture, {
      props: { open: true, disabled: true, onClose: vi.fn(), onSubmit: vi.fn() },
    })
    screen.getByRole('button', { name: 'Cancel' }).focus()
    await view.rerender({ disabled: false })
    await waitFor(() =>
      expect(document.activeElement).toBe(screen.getByRole('textbox', { name: 'Quick capture' })),
    )
  })

  it('resets a task draft after authentication authority changes', async () => {
    const view = render(QuickCapture, {
      props: {
        open: true,
        draftFenceGeneration: 0,
        onClose: vi.fn(),
        onSubmit: vi.fn(),
      },
    })
    await fireEvent.input(screen.getByRole('textbox', { name: 'Quick capture' }), {
      target: { value: 'Old authority task' },
    })

    await view.rerender({ draftFenceGeneration: 1 })

    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Quick capture' }).value).toBe('')
  })
})
