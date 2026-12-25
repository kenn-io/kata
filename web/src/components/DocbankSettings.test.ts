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
const connected: DaemonDocbankSettings = { connected: true, can_connect: true, connecting: false }

function settings(docbank: DaemonDocbankSettings) {
  return {
    timezone: '',
    backup: { dir: '', interval: '', retain: '' },
    backup_locked: false,
    docbank,
  }
}

// A daemon whose reads return each status in turn, repeating the last one.
function daemon(...reads: (DaemonDocbankSettings | Error | Response)[]) {
  const puts: unknown[] = []
  let index = 0
  const fetcher = vi.fn<typeof fetch>(async (_input, init) => {
    if (init?.method === 'PUT') {
      puts.push(requestJSON(init.body))
      return Response.json(settings({ ...found, connecting: true }))
    }
    const next = reads[Math.min(index++, reads.length - 1)]!
    if (next instanceof Error) throw next
    if (next instanceof Response) return next
    return Response.json(settings(next))
  })
  return { fetcher, puts }
}

async function settle(ms = 0): Promise<void> {
  await vi.advanceTimersByTimeAsync(ms)
}

// Advances the fake clock until the page shows what the test waits for, however long Kata takes to answer.
async function until(check: () => void): Promise<void> {
  for (let step = 0; step < 300; step++) {
    try {
      return check()
    } catch {
      await settle(500)
    }
  }
  check()
}

const command = () =>
  screen.queryByRole('button', { name: 'Copy setup command: kata docbank setup' })
const connect = () => screen.queryByRole('button', { name: 'Connect Docbank' })

describe('DocbankSettings', () => {
  afterEach(() => {
    cleanup()
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  test.each(['settings', 'task'] as const)(
    'connects in %s and waits for Kata to come back',
    async (part) => {
      vi.useFakeTimers()
      const confirm = vi.fn().mockReturnValue(true)
      if (part === 'settings') confirm.mockReturnValueOnce(false)
      vi.stubGlobal('confirm', confirm)
      const { fetcher, puts } = daemon(
        found,
        new Error('restarting'),
        new Response('', { status: 401 }),
        connected,
      )
      const onSaved = vi.fn()
      const { container } = render(DocbankSettings, { part, postFetch: fetcher, onSaved })
      await settle()

      if (part === 'settings') {
        expect(
          screen.getByText('Store task attachments in the Docbank on the machine running Kata.'),
        ).toBeTruthy()
        await fireEvent.click(connect()!)
        expect(confirm).toHaveBeenCalledWith(
          `Every issue reader and metadata writer served by this daemon can read any file in the Docbank vault at ${vault}. Connect Docbank and restart Kata? Everyone using it disconnects briefly. If you sign in with a token, you'll enter it again.`,
        )
        expect(puts).toEqual([])
      }

      await fireEvent.click(connect()!)
      await settle()
      expect(puts).toEqual([{ connect_docbank: true }])
      expect(screen.getByRole('status').textContent).toBe('Restarting Kata…')
      if (part === 'settings') expect(connect()).toHaveProperty('disabled', true)
      expect(onSaved).not.toHaveBeenCalled()

      await until(() => expect(screen.getByText('Docbank is connected.')).toBeTruthy())
      expect(onSaved).toHaveBeenCalledOnce()
      if (part === 'task') expect(container.textContent?.trim()).toBe('Docbank is connected.')
    },
  )

  test('tells the person to open Kata again when it never comes back', async () => {
    vi.useFakeTimers()
    vi.stubGlobal('confirm', () => true)
    const { fetcher } = daemon(found, new Error('gone'))
    render(DocbankSettings, { part: 'settings', postFetch: fetcher })
    await settle()
    await fireEvent.click(connect()!)
    await until(() => expect(screen.getByText("Couldn't reconnect. Open Kata again.")).toBeTruthy())
  })

  test.each([
    ['settings', found, true],
    ['settings', notFound, false],
    ['task', found, true],
    ['task', notFound, false],
  ] as const)('shows why setup failed in %s', async (part, after, offeredAgain) => {
    vi.useFakeTimers()
    vi.stubGlobal('confirm', () => true)
    const error = 'docbank vault is locked; inspect /srv/kata/daemon.log'
    const { fetcher } = daemon(found, { ...after, error })
    render(DocbankSettings, { part, postFetch: fetcher })
    await settle()
    await fireEvent.click(connect()!)
    await until(() => expect(screen.getByText("Couldn't connect Docbank.")).toBeTruthy())
    const reason = screen.getByText(error)
    // A long path wraps after a separator rather than inside its file name.
    expect(reason.querySelectorAll('wbr')).toHaveLength(3)
    if (offeredAgain) expect(connect()).toHaveProperty('disabled', false)
    else expect(connect()).toBeNull()
  })

  const manual =
    "Docbank is on the machine running Kata, but Kata can't restart itself to connect it, so kata docbank setup won't work here. Add this to Kata's config.toml, then stop and start Kata the way you first started it, such as with its service manager:"

  test.each([
    [
      'settings',
      notFound,
      "Docbank isn't on the machine running Kata. Install it, or set it up with:",
    ],
    ['settings', stuck, manual],
    ['task', notFound, undefined],
    ['task', stuck, manual],
  ] as const)(
    'withholds Connect in %s and shows fallback guidance',
    async (part, docbank, explanation) => {
      vi.useFakeTimers()
      const { container } = render(DocbankSettings, { part, postFetch: daemon(docbank).fetcher })
      await settle()
      expect(connect()).toBeNull()
      if (part === 'task' && docbank === notFound) expect(container.textContent?.trim()).toBe('')
      else {
        // The note's text spans its inline code, so match the whole paragraph.
        expect(
          screen.getByText(
            (_, node) =>
              node?.tagName === 'P' &&
              node.textContent?.replace(/\s+/g, ' ').trim() === explanation,
          ),
        ).toBeTruthy()
        const config = screen.queryByRole('button', {
          name: 'Copy config: [docbank]\nlocal = true',
        })
        if (docbank === stuck) {
          expect(config).toBeTruthy()
          expect(command()).toBeNull()
        } else expect(command()).toBeTruthy()
      }
    },
  )

  test.each(['settings', 'task'] as const)(
    'puts the vault access warning after the manual config in %s',
    async (part) => {
      vi.useFakeTimers()
      render(DocbankSettings, { part, postFetch: daemon(stuck).fetcher })
      await settle()
      const warning = screen.getByText(
        `Every issue reader and metadata writer served by this daemon can read any file in the Docbank vault at ${vault}.`,
      )
      const explanation = screen.getByText(/Docbank is on the machine running Kata/)
      const config = screen.getByRole('button', { name: 'Copy config: [docbank]\nlocal = true' })
      const follows = (a: Node, b: Node) =>
        Boolean(a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING)
      expect(follows(explanation, config)).toBe(true)
      expect(follows(config, warning)).toBe(true)
    },
  )

  test('reads Settings again from Try again after a failed read', async () => {
    vi.useFakeTimers()
    const { fetcher } = daemon(new Error('offline'), found)
    render(DocbankSettings, { part: 'settings', postFetch: fetcher })
    await settle()
    expect(screen.getByText("Couldn't load Docbank.")).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: 'Try again' }))
    await settle()
    expect(screen.queryByText("Couldn't load Docbank.")).toBeNull()
    expect(connect()).toBeTruthy()
  })
})
