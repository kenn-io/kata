import { cleanup, fireEvent, render, screen } from '@testing-library/svelte'
import { afterEach, describe, expect, test, vi } from 'vitest'

import type { DaemonDocbankSettings } from '../lib/api/generated'
import { requestJSON } from '../test/fetch'
import DocbankSettings from './DocbankSettings.svelte'

const vault = '/home/example/.docbank'
const found: DaemonDocbankSettings = {
  connected: false,
  can_connect: true,
  connecting: false,
  vault,
}
const notFound: DaemonDocbankSettings = { connected: false, can_connect: true, connecting: false }
const stuck: DaemonDocbankSettings = { ...found, can_connect: false }

function settings(docbank: DaemonDocbankSettings) {
  return {
    timezone: '',
    backup: { dir: '', interval: '', retain: '' },
    backup_locked: false,
    docbank,
  }
}

// A daemon whose reads return each status in turn, repeating the last one.
function daemon(...reads: (DaemonDocbankSettings | Error)[]) {
  const puts: unknown[] = []
  let index = 0
  const fetcher = vi.fn<typeof fetch>(async (_input, init) => {
    if (init?.method === 'PUT') {
      puts.push(requestJSON(init.body))
      return Response.json(settings({ ...found, connecting: true }))
    }
    const next = reads[Math.min(index++, reads.length - 1)]!
    if (next instanceof Error) throw next
    return Response.json(settings(next))
  })
  return { fetcher, puts }
}

async function settle(ms = 0): Promise<void> {
  await vi.advanceTimersByTimeAsync(ms)
}

const command = () =>
  screen.queryByRole('button', { name: 'Copy setup command: kata docbank setup' })

describe('DocbankSettings', () => {
  afterEach(() => {
    cleanup()
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  test('connects after the warning is confirmed and waits for Kata to come back', async () => {
    vi.useFakeTimers()
    const confirm = vi.fn().mockReturnValueOnce(false).mockReturnValueOnce(true)
    vi.stubGlobal('confirm', confirm)
    const { fetcher, puts } = daemon(found, new Error('restarting'), {
      ...found,
      connected: true,
    })
    const onSaved = vi.fn()
    render(DocbankSettings, { part: 'settings', postFetch: fetcher, onSaved })
    await settle()
    expect(
      screen.getByText('Store task attachments in the Docbank on the machine running Kata.'),
    ).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: 'Connect Docbank' }))
    expect(confirm).toHaveBeenCalledWith(
      `Every issue reader and metadata writer served by this daemon can read any file in the Docbank vault at ${vault}. Connect Docbank and restart Kata? Everyone using it disconnects briefly. If you sign in with a token, you'll enter it again.`,
    )
    expect(puts).toEqual([])

    await fireEvent.click(screen.getByRole('button', { name: 'Connect Docbank' }))
    await settle()
    expect(puts).toEqual([{ connect_docbank: true }])
    expect(screen.getByRole('status').textContent).toBe('Restarting Kata…')
    expect(screen.getByRole('button', { name: 'Connect Docbank' })).toHaveProperty('disabled', true)

    await settle(2000)
    expect(onSaved).not.toHaveBeenCalled()
    await settle(2000)
    expect(screen.getByText('Docbank is connected.')).toBeTruthy()
    expect(onSaved).toHaveBeenCalledOnce()
  })

  test('shows why setup failed and offers Connect again', async () => {
    vi.useFakeTimers()
    vi.stubGlobal('confirm', () => true)
    const { fetcher } = daemon(found, {
      ...found,
      error: 'docbank vault is locked',
    })
    render(DocbankSettings, { part: 'settings', postFetch: fetcher })
    await settle()
    await fireEvent.click(screen.getByRole('button', { name: 'Connect Docbank' }))
    await settle(2000)
    expect(screen.getByText("Couldn't connect Docbank.")).toBeTruthy()
    expect(screen.getByText('docbank vault is locked')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Connect Docbank' })).toHaveProperty(
      'disabled',
      false,
    )
  })

  test('tells the person to open Kata again when it never comes back', async () => {
    vi.useFakeTimers()
    vi.stubGlobal('confirm', () => true)
    const { fetcher } = daemon(found, new Error('gone'))
    render(DocbankSettings, { part: 'settings', postFetch: fetcher })
    await settle()
    await fireEvent.click(screen.getByRole('button', { name: 'Connect Docbank' }))
    await settle(122_000)
    expect(screen.getByText("Couldn't reconnect. Open Kata again.")).toBeTruthy()
  })

  test.each([
    [notFound, "Docbank isn't on the machine running Kata. Install it, or set it up with:"],
    [
      stuck,
      "Docbank is on the machine running Kata, but Kata can't restart itself to connect it. To see why, run:",
    ],
  ])('names the setup command in Settings when Connect would fail', async (docbank, text) => {
    vi.useFakeTimers()
    render(DocbankSettings, { part: 'settings', postFetch: daemon(docbank).fetcher })
    await settle()
    expect(screen.getByText(text)).toBeTruthy()
    expect(command()).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Connect Docbank' })).toBeNull()
  })

  test('connects in place from a task in a project this computer stores', async () => {
    vi.useFakeTimers()
    vi.stubGlobal('confirm', () => true)
    const { fetcher, puts } = daemon(found, new Error('restarting'), {
      ...found,
      connected: true,
    })
    const onSaved = vi.fn()
    const { container } = render(DocbankSettings, {
      part: 'task',
      postFetch: fetcher,
      onSaved,
    })
    await settle()
    await fireEvent.click(screen.getByRole('button', { name: 'Connect Docbank' }))
    await settle()
    expect(puts).toEqual([{ connect_docbank: true }])
    expect(screen.getByRole('status').textContent).toBe('Restarting Kata…')
    await settle(4000)
    expect(onSaved).toHaveBeenCalledOnce()
    expect(container.textContent?.trim()).toBe('Docbank is connected.')
  })

  test('reads Settings again from Try again after a failed read', async () => {
    vi.useFakeTimers()
    const { fetcher } = daemon(new Error('offline'), found)
    render(DocbankSettings, { part: 'settings', postFetch: fetcher })
    await settle()
    expect(screen.getByText("Couldn't load Docbank.")).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: 'Try again' }))
    await settle()
    expect(screen.queryByText("Couldn't load Docbank.")).toBeNull()
    expect(screen.getByRole('button', { name: 'Connect Docbank' })).toBeTruthy()
  })

  test.each([
    [notFound, false],
    [stuck, false],
    [found, true],
  ])('offers Connect on a task only when it can work', async (docbank, offered) => {
    vi.useFakeTimers()
    const { container } = render(DocbankSettings, {
      part: 'task',
      postFetch: daemon(docbank).fetcher,
    })
    await settle()
    expect(Boolean(screen.queryByRole('button', { name: 'Connect Docbank' }))).toBe(offered)
    if (!offered) expect(container.textContent?.trim()).toBe('')
  })

  test.each(['settings', 'task'] as const)(
    'shows a setup failure in %s after Docbank is no longer found',
    async (part) => {
      vi.useFakeTimers()
      vi.stubGlobal('confirm', () => true)
      const { fetcher } = daemon(found, {
        ...notFound,
        error: 'docbank is not running',
      })
      render(DocbankSettings, { part, postFetch: fetcher })
      await settle()
      await fireEvent.click(screen.getByRole('button', { name: 'Connect Docbank' }))
      await settle(2000)
      expect(screen.getByText("Couldn't connect Docbank.")).toBeTruthy()
      expect(screen.getByText('docbank is not running')).toBeTruthy()
      expect(screen.queryByRole('button', { name: 'Connect Docbank' })).toBeNull()
    },
  )

  test('keeps waiting through a refused read while the page signs in again', async () => {
    vi.useFakeTimers()
    vi.stubGlobal('confirm', () => true)
    let reads = 0
    const fetcher = vi.fn<typeof fetch>(async (_input, init) => {
      if (init?.method === 'PUT') return Response.json(settings({ ...found, connecting: true }))
      reads++
      if (reads === 1) return Response.json(settings(found))
      if (reads === 2) return Response.json({}, { status: 401 })
      return Response.json(settings({ ...found, connected: true }))
    })
    const onSaved = vi.fn()
    render(DocbankSettings, { part: 'settings', postFetch: fetcher, onSaved })
    await settle()
    await fireEvent.click(screen.getByRole('button', { name: 'Connect Docbank' }))
    await settle(2000)
    expect(screen.getByRole('status').textContent).toBe('Restarting Kata…')
    await settle(2000)
    expect(screen.getByText('Docbank is connected.')).toBeTruthy()
    expect(onSaved).toHaveBeenCalledOnce()
  })
})
