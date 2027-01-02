import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { KataTaskDetail } from '../lib/kata/types'

import Checklist from './Checklist.svelte'

function makeIssue(
  checklist: KataTaskDetail['issue']['metadata']['checklist'] = [],
  overrides: Partial<KataTaskDetail['issue']> = {},
): KataTaskDetail {
  return {
    issue: {
      id: 1,
      uid: 'issue-1',
      project_id: 1,
      project_uid: 'project-1',
      project_name: 'example-project',
      short_id: 'I-1',
      qualified_id: 'example-project#1',
      title: 'Ship the thing',
      body: 'Body',
      status: 'open',
      metadata: { checklist },
      revision: 1,
      author: 'user-a',
      created_at: '2026-06-01T12:00:00Z',
      updated_at: '2026-06-01T12:00:00Z',
      ...overrides,
    },
    comments: [],
    labels: [],
    links: [],
  }
}

describe('Checklist', () => {
  afterEach(() => {
    cleanup()
  })

  it('reveals the add field when requested', async () => {
    render(Checklist, { props: { issue: makeIssue(), onPatchMetadata: vi.fn(async () => true) } })
    expect(screen.queryByRole('textbox', { name: 'New checklist item' })).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    expect(screen.getByRole('textbox', { name: 'New checklist item' })).toBeTruthy()
  })

  it('shows and edits malformed checklists', async () => {
    const onPatchMetadata = vi.fn(async () => true)
    const malformed = [
      { id: 'same', text: 'First', done: false },
      { id: 'same', text: 'Second', done: false, extra: 'kept' },
      'junk',
    ] as unknown as KataTaskDetail['issue']['metadata']['checklist']
    const { rerender } = render(Checklist, {
      props: { issue: makeIssue(malformed), onPatchMetadata },
    })
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Second' }))
    expect(onPatchMetadata).toHaveBeenLastCalledWith('issue-1', {
      checklist: [
        { id: 'same', text: 'First', done: false },
        { id: 'same', text: 'Second', done: true, extra: 'kept' },
        'junk',
      ],
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Remove First' }))
    expect(onPatchMetadata).toHaveBeenLastCalledWith('issue-1', {
      checklist: [{ id: 'same', text: 'Second', done: false, extra: 'kept' }, 'junk'],
    })
    const notAList = { junk: true } as unknown as typeof malformed
    await rerender({ issue: makeIssue(notAList), onPatchMetadata })
    expect(screen.queryByRole('checkbox')).toBeNull()
    expect(screen.getByText("This checklist can't be read.")).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Add item' })).toBeNull()
    expect(screen.queryByRole('textbox', { name: 'New checklist item' })).toBeNull()
  })

  const shared = (text: string, extra: string) => ({ id: 'same', text, done: false, extra })
  it.each([
    ['its item is removed', [shared('Send', 'a'), shared('Other', 'b')], [1]],
    ['its item is removed and a twin stays', [shared('Send', 'a'), shared('Send', 'b')], [1]],
    [
      'an earlier item is removed',
      [shared('Other', 'a'), shared('Send', 'b'), shared('Send', 'c')],
      [1, 2],
    ],
    [
      'the items are reordered',
      [shared('Other', 'a'), shared('Send', 'b'), shared('Send', 'c')],
      [0, 2, 1],
    ],
  ])('ends the rename of an item with a shared ID when %s', async (_name, items, kept) => {
    const onPatchMetadata = vi.fn(async () => true)
    const { rerender } = render(Checklist, { props: { issue: makeIssue(items), onPatchMetadata } })
    await fireEvent.click(screen.getAllByRole('button', { name: 'Rename Send' })[0]!)
    const field = screen.getByRole('textbox', { name: 'Rename checklist item' })
    await fireEvent.input(field, { target: { value: 'Draft' } })

    // A refresh that leaves the list as it was does not interrupt.
    await rerender({ issue: makeIssue(structuredClone(items)), onPatchMetadata })
    expect(field.isConnected).toBe(true)

    await rerender({ issue: makeIssue(kept.map((index) => items[index]!)), onPatchMetadata })
    await fireEvent.keyDown(field, { key: 'Enter' })
    expect(screen.queryByRole('textbox', { name: 'Rename checklist item' })).toBeNull()
    expect(screen.queryByText('Draft')).toBeNull()
    expect(onPatchMetadata).not.toHaveBeenCalled()
  })

  it('keeps renaming an item with a unique ID while the rest of the list changes', async () => {
    const onPatchMetadata = vi.fn(async () => true)
    const item = { id: 'own', text: 'Send', done: false }
    const others = [shared('Other', 'a'), shared('Other', 'b')]
    const { rerender } = render(Checklist, {
      props: { issue: makeIssue([...others, item]), onPatchMetadata },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Rename Send' }))
    const field = screen.getByRole('textbox', { name: 'Rename checklist item' })
    await fireEvent.input(field, { target: { value: 'Send report' } })

    await rerender({ issue: makeIssue([item, { ...others[1]!, done: true }]), onPatchMetadata })
    expect(field.isConnected).toBe(true)
    await fireEvent.keyDown(field, { key: 'Enter' })
    expect(onPatchMetadata).toHaveBeenCalledWith('issue-1', {
      checklist: [
        { ...item, text: 'Send report' },
        { ...others[1]!, done: true },
      ],
    })
  })

  it('ends a rename when another item takes its ID', async () => {
    const onPatchMetadata = vi.fn(async () => true)
    const item = { id: 'same', text: 'Send', done: false }
    const { rerender } = render(Checklist, { props: { issue: makeIssue([item]), onPatchMetadata } })
    await fireEvent.click(screen.getByRole('button', { name: 'Rename Send' }))
    await rerender({ issue: makeIssue([shared('Send', 'a'), item]), onPatchMetadata })
    expect(screen.queryByRole('textbox', { name: 'Rename checklist item' })).toBeNull()
  })

  it('removes the chosen row when a repeated ID looks like another row', async () => {
    const onPatchMetadata = vi.fn(async () => true)
    const items = [
      { id: 'a:2', text: 'First', done: true },
      { id: 'a', text: 'Second', done: false },
      { id: 'a', text: 'Third', done: false },
    ]
    render(Checklist, { props: { issue: makeIssue(items), onPatchMetadata } })
    await fireEvent.click(screen.getByRole('button', { name: 'Remove Third' }))
    expect(onPatchMetadata).toHaveBeenLastCalledWith('issue-1', { checklist: items.slice(0, 2) })
  })

  it('full-replaces checklist metadata for add, toggle, and remove', async () => {
    const onPatchMetadata = vi.fn(async () => true)

    const { rerender } = render(Checklist, {
      props: {
        issue: makeIssue([{ id: 'item-1', text: 'Send', done: false }]),
        onPatchMetadata,
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    const item = screen.getByLabelText('New checklist item')
    await fireEvent.input(item, {
      target: { value: 'Confirm' },
    })
    await fireEvent.keyDown(item, { key: 'Enter', keyCode: 229 })
    expect(onPatchMetadata).not.toHaveBeenCalled()
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))

    expect(onPatchMetadata).toHaveBeenLastCalledWith('issue-1', {
      checklist: [
        { id: 'item-1', text: 'Send', done: false },
        { id: expect.any(String) as unknown, text: 'Confirm', done: false },
      ],
    })
    expect(screen.getByLabelText<HTMLInputElement>('New checklist item').value).toBe('Confirm')

    await rerender({
      issue: makeIssue([
        { id: 'item-1', text: 'Send', done: false },
        { id: 'item-2', text: 'Confirm', done: false },
      ]),
      draftResetGeneration: 1,
      onPatchMetadata,
    })
    expect(screen.getByLabelText<HTMLInputElement>('New checklist item').value).toBe('')
    await fireEvent.click(screen.getByLabelText('Send'))

    expect(onPatchMetadata).toHaveBeenLastCalledWith('issue-1', {
      checklist: [
        { id: 'item-1', text: 'Send', done: true },
        { id: 'item-2', text: 'Confirm', done: false },
      ],
    })

    await rerender({
      issue: makeIssue([{ id: 'item-1', text: 'Send', done: false }]),
      onPatchMetadata,
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Remove Send' }))

    expect(onPatchMetadata).toHaveBeenLastCalledWith('issue-1', { checklist: [] })
  })

  it('keeps a failed rename draft for retry and returns focus once it is saved', async () => {
    const onPatchMetadata = vi.fn().mockResolvedValueOnce(false).mockResolvedValueOnce(true)
    const { rerender } = render(Checklist, {
      props: { issue: makeIssue([{ id: 'item-1', text: 'Send', done: false }]), onPatchMetadata },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Rename Send' }))
    const rename = screen.getByRole('textbox', { name: 'Rename checklist item' })
    await fireEvent.input(rename, {
      target: { value: 'Send report' },
    })
    await fireEvent.keyDown(rename, { key: 'Escape', isComposing: true })
    expect(rename.isConnected).toBe(true)
    await fireEvent.keyDown(rename, { key: 'Enter', keyCode: 229 })
    expect(onPatchMetadata).not.toHaveBeenCalled()
    await fireEvent.keyDown(rename, { key: 'Enter' })
    await vi.waitFor(() => expect(onPatchMetadata).toHaveBeenCalledOnce())
    expect(
      screen.getByRole<HTMLInputElement>('textbox', { name: 'Rename checklist item' }).value,
    ).toBe('Send report')
    await fireEvent.keyDown(screen.getByRole('textbox', { name: 'Rename checklist item' }), {
      key: 'Enter',
    })
    expect(onPatchMetadata).toHaveBeenCalledTimes(2)
    expect(onPatchMetadata).toHaveBeenLastCalledWith('issue-1', {
      checklist: [{ id: 'item-1', text: 'Send report', done: false }],
    })
    await rerender({
      issue: makeIssue([{ id: 'item-1', text: 'Send report', done: false }]),
      onPatchMetadata,
    })
    await waitFor(() =>
      expect(document.activeElement).toBe(
        screen.getByRole('button', { name: 'Rename Send report' }),
      ),
    )
    expect(screen.queryByRole('textbox', { name: 'Rename checklist item' })).toBeNull()
  })

  it('clears the add-item draft when the selected task changes', async () => {
    const { rerender } = render(Checklist, {
      props: {
        issue: makeIssue(),
        onPatchMetadata: vi.fn(async () => true),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    await fireEvent.input(screen.getByLabelText('New checklist item'), {
      target: { value: 'Leaked draft' },
    })
    await rerender({
      issue: makeIssue([], { uid: 'issue-2', short_id: 'I-2', qualified_id: 'example-project#2' }),
      onPatchMetadata: vi.fn(async () => true),
    })

    expect(screen.getByLabelText<HTMLInputElement>('New checklist item').value).toBe('')
  })

  it('preserves the add-item draft when the mutation transport fails', async () => {
    const onPatchMetadata = vi.fn(async () => false)
    render(Checklist, {
      props: {
        issue: makeIssue(),
        onPatchMetadata,
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    await fireEvent.input(screen.getByLabelText('New checklist item'), {
      target: { value: 'Keep this draft' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))

    await waitFor(() => expect(onPatchMetadata).toHaveBeenCalledOnce())
    expect(screen.getByLabelText<HTMLInputElement>('New checklist item').value).toBe(
      'Keep this draft',
    )
  })

  it('resets the add-item draft after authentication authority changes', async () => {
    const view = render(Checklist, {
      props: {
        issue: makeIssue(),
        draftFenceGeneration: 0,
        onPatchMetadata: vi.fn(async () => true),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    await fireEvent.input(screen.getByLabelText('New checklist item'), {
      target: { value: 'Old authority item' },
    })
    await view.rerender({ draftFenceGeneration: 1 })

    expect(screen.getByLabelText<HTMLInputElement>('New checklist item').value).toBe('')
  })

  it('keeps checklist mutations disabled while the owning snapshot is stale', async () => {
    const onPatchMetadata = vi.fn(async () => true)
    render(Checklist, {
      props: {
        issue: makeIssue([{ id: 'item-1', text: 'Send', done: false }]),
        disabled: true,
        onPatchMetadata,
      },
    })

    expect(screen.getByLabelText<HTMLInputElement>('Send').disabled).toBe(true)
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Remove Send' }).disabled).toBe(
      true,
    )
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Add item' }).disabled).toBe(true)

    await fireEvent.click(screen.getByLabelText('Send'))
    expect(onPatchMetadata).not.toHaveBeenCalled()
  })
})
