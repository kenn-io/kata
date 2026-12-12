import { cleanup, fireEvent, render, screen } from '@testing-library/svelte'
import { afterEach, describe, expect, test, vi } from 'vitest'

import type { DaemonSettings as Settings, DaemonSettingsInput } from '../lib/api/generated'
import { isRecord, requestJSON } from '../test/fetch'
import DaemonSettings from './DaemonSettings.svelte'

function settings(patch: Partial<Settings> = {}): Settings {
  return {
    timezone: '',
    backup: { dir: '', interval: '', retain: '' },
    backup_locked: false,
    docbank: { connected: false, can_connect: false, connecting: false },
    ...patch,
  }
}

async function settle(): Promise<void> {
  await vi.advanceTimersByTimeAsync(0)
}

// Reads a save body as the daemon would, rejecting fields with the wrong type.
function settingsInput(value: unknown): DaemonSettingsInput {
  if (!isRecord(value)) throw new Error('Expected a settings object')
  const input: DaemonSettingsInput = {}
  if (value.timezone !== undefined) {
    if (typeof value.timezone !== 'string') throw new Error('Expected a string time zone')
    input.timezone = value.timezone
  }
  const backup = value.backup
  if (backup !== undefined) {
    if (
      !isRecord(backup) ||
      typeof backup.dir !== 'string' ||
      typeof backup.interval !== 'string' ||
      (backup.keep !== undefined && typeof backup.keep !== 'number')
    )
      throw new Error('Unexpected backup settings')
    input.backup = {
      dir: backup.dir,
      interval: backup.interval,
      ...(backup.keep === undefined ? {} : { keep: backup.keep }),
    }
  }
  return input
}

// A daemon that applies each save and answers with the applied settings.
function daemon(initial: Settings) {
  let current = initial
  // Raw request bodies, so assertions also catch fields the daemon would ignore.
  const puts: unknown[] = []
  const fetcher = vi.fn<typeof fetch>(async (_input, init) => {
    if (init?.method === 'PUT') {
      const raw = requestJSON(init.body)
      puts.push(raw)
      const body = settingsInput(raw)
      if (body.timezone !== undefined) current = { ...current, timezone: body.timezone }
      if (body.backup) {
        const { dir, interval, keep } = body.backup
        current = {
          ...current,
          backup: dir
            ? { dir, interval, retain: keep === undefined ? current.backup.retain : String(keep) }
            : { ...current.backup, dir: '' },
        }
      }
    }
    return Response.json(current)
  })
  return { fetcher, puts }
}

describe('DaemonSettings', () => {
  afterEach(() => {
    cleanup()
    vi.useRealTimers()
  })

  test('refreshes a clean time zone on focus', async () => {
    vi.useFakeTimers()
    const server = daemon(settings())
    render(DaemonSettings, { props: { part: 'general', postFetch: server.fetcher } })
    await settle()
    await server.fetcher('/api/v1/daemon/settings', {
      method: 'PUT',
      body: JSON.stringify({ timezone: 'Europe/Paris' }),
    })
    window.dispatchEvent(new Event('focus'))
    await settle()
    expect(screen.getByRole('button', { name: 'Time zone: Europe/Paris' })).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Time zone: Europe/Paris' }))
    await fireEvent.mouseDown(screen.getByRole('option', { name: /^UTC/ }))
    const calls = server.fetcher.mock.calls.length
    window.dispatchEvent(new Event('focus'))
    await settle()
    expect(screen.getByRole('button', { name: 'Time zone: UTC' })).not.toBeNull()
    expect(server.fetcher).toHaveBeenCalledTimes(calls)
  })

  test.each([false, true])(
    'keeps backup edits when an earlier refresh finishes later (save: %s)',
    async (save) => {
      vi.useFakeTimers()
      const old = settings({ backup: { dir: '/srv/old', interval: '24h', retain: '5' } })
      const updated = settings({ backup: { dir: '/srv/new', interval: '24h', retain: '7' } })
      let release: ((response: Response) => void) | undefined
      let reads = 0
      const fetcher = vi.fn<typeof fetch>(async (_input, init) => {
        if (init?.method === 'PUT') return Response.json(updated)
        if (++reads === 1) return Response.json(old)
        return new Promise<Response>((resolve) => {
          release = resolve
        })
      })
      render(DaemonSettings, { props: { part: 'backups', postFetch: fetcher } })
      await settle()
      window.dispatchEvent(new Event('focus'))
      await settle()
      await fireEvent.input(screen.getByLabelText('Folder'), { target: { value: '/srv/new' } })
      await fireEvent.input(screen.getByLabelText('Keep'), { target: { value: '7' } })
      if (save) {
        await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
        await settle()
      }
      release!(Response.json(old))
      await settle()
      expect(screen.getByLabelText('Folder')).toHaveProperty('value', '/srv/new')
      expect(screen.getByLabelText('Keep')).toHaveProperty('value', '7')
      if (save) expect(screen.getByRole('status').textContent).toBe('Saved')
    },
  )

  test.each([
    ['set', '', 'Not set', 'Europe/Paris'],
    ['clear', 'Europe/Paris', 'Europe/Paris', ''],
  ])('%s a time zone', async (_name, initial, label, zone) => {
    vi.useFakeTimers()
    const server = daemon(settings({ timezone: initial }))
    const onSaved = vi.fn()
    render(DaemonSettings, { props: { part: 'general', postFetch: server.fetcher, onSaved } })
    await settle()
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: `Time zone: ${label}` }))
    if (zone) {
      await fireEvent.input(screen.getByRole('combobox', { name: 'Time zone' }), {
        target: { value: zone },
      })
      await fireEvent.mouseDown(screen.getByRole('option', { name: /Europe\/Paris/ }))
    } else {
      await fireEvent.mouseDown(screen.getByRole('option', { name: 'Not set' }))
    }
    await settle()
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await settle()
    expect(server.puts).toEqual([{ timezone: zone }])
    expect(screen.getByRole('button', { name: `Time zone: ${zone || 'Not set'}` })).not.toBeNull()
    expect(screen.getByRole('status').textContent).toBe('Saved')
    expect(onSaved).toHaveBeenCalledTimes(1)
  })

  test.each([
    ['24h', 'Every day', '168h', false],
    ['48h', '48h', '48h', false],
    ['6h', 'Every 6 hours', '', true],
  ])(
    'shows the age rule and saves the backup policy: %s',
    async (interval, label, savedInterval, disable) => {
      vi.useFakeTimers()
      const server = daemon(
        settings({ backup: { dir: '/srv/kata-backups', interval, retain: '720h' } }),
      )
      const onSaved = vi.fn()
      render(DaemonSettings, { props: { part: 'backups', postFetch: server.fetcher, onSaved } })
      await settle()
      if (interval === '24h' && !disable)
        expect(screen.getByText('Blank keeps backups for 720h.')).not.toBeNull()
      const save = screen.getByRole('button', { name: 'Save' })
      expect(save).toHaveProperty('disabled', true)
      if (disable) {
        await fireEvent.input(screen.getByLabelText('Folder'), { target: { value: '' } })
        expect(screen.getByLabelText('Keep')).toHaveProperty('disabled', true)
      } else {
        const intervalControl = screen.getByRole('combobox', { name: `How often: ${label}` })
        if (interval === '24h') {
          await fireEvent.click(intervalControl)
          await fireEvent.click(screen.getByRole('option', { name: 'Every week' }))
        }
        await fireEvent.input(screen.getByLabelText('Keep'), { target: { value: '7' } })
        expect(screen.queryByText(/Blank keeps/)).toBeNull()
      }
      await fireEvent.click(save)
      await settle()
      expect(server.puts).toEqual([
        {
          backup: disable
            ? { dir: '', interval: '' }
            : { dir: '/srv/kata-backups', interval: savedInterval, keep: 7 },
        },
      ])
      if (!disable) expect(screen.getByLabelText('Keep')).toHaveProperty('value', '7')
      expect(screen.getByRole('status').textContent).toBe('Saved')
      expect(save).toHaveProperty('disabled', true)
      if (disable) {
        window.dispatchEvent(new Event('focus'))
        await settle()
        expect(save).toHaveProperty('disabled', true)
      }
      expect(onSaved).not.toHaveBeenCalled()
    },
  )

  test('keeps the draft and holds the save while authority is away', async () => {
    vi.useFakeTimers()
    const server = daemon(
      settings({ backup: { dir: '/srv/kata-backups', interval: '24h', retain: '5' } }),
    )
    const view = render(DaemonSettings, {
      props: { part: 'backups', postFetch: server.fetcher, authorized: true },
    })
    await settle()
    await fireEvent.input(screen.getByLabelText('Keep'), { target: { value: '9' } })
    const save = screen.getByRole('button', { name: 'Save' })
    expect(save).toHaveProperty('disabled', false)

    await view.rerender({ part: 'backups', postFetch: server.fetcher, authorized: false })
    expect(save).toHaveProperty('disabled', true)
    await fireEvent.input(screen.getByLabelText('Folder'), {
      target: { value: '/srv/kata-copies' },
    })

    await view.rerender({ part: 'backups', postFetch: server.fetcher, authorized: true })
    await settle()
    expect(server.fetcher).toHaveBeenCalledTimes(1)
    expect(screen.getByLabelText('Folder')).toHaveProperty('value', '/srv/kata-copies')
    expect(screen.getByLabelText('Keep')).toHaveProperty('value', '9')
    await fireEvent.click(save)
    await settle()
    expect(server.puts).toEqual([{ backup: { dir: '/srv/kata-copies', interval: '24h', keep: 9 } }])
  })

  test('disables the rows when the environment sets backups', async () => {
    vi.useFakeTimers()
    const server = daemon(
      settings({ backup_locked: true, backup: { dir: '/srv/b', interval: '24h', retain: '' } }),
    )
    render(DaemonSettings, { props: { part: 'backups', postFetch: server.fetcher } })
    await settle()

    expect(screen.getByText("Set by this server's environment.")).not.toBeNull()
    expect(screen.getByLabelText('Folder')).toHaveProperty('disabled', true)
    expect(screen.getByLabelText('Keep')).toHaveProperty('disabled', true)
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull()
  })

  test.each([
    [422, 'backup folder must be absolute', 'backup.dir'],
    [500, 'apply failed', undefined],
  ])('reports a save failure %s and keeps the draft', async (status, message, field) => {
    vi.useFakeTimers()
    const fetcher = vi.fn<typeof fetch>(async (_input, init) =>
      init?.method === 'PUT'
        ? Response.json(
            {
              error: {
                code: status === 500 ? 'internal' : 'validation',
                message,
                ...(field ? { data: { field } } : {}),
              },
            },
            { status },
          )
        : Response.json(settings()),
    )
    render(DaemonSettings, { props: { part: 'backups', postFetch: fetcher } })
    await settle()
    await fireEvent.input(screen.getByLabelText('Folder'), { target: { value: '/srv/b' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await settle()
    expect(screen.getByText(message)).not.toBeNull()
    expect(screen.getByLabelText('Folder').getAttribute('aria-invalid')).toBe(field ? 'true' : null)
    if (field === 'backup.dir') {
      const notice = screen.getByText('backup folder must be absolute')
      expect(
        notice.compareDocumentPosition(screen.getByText('How often')) &
          Node.DOCUMENT_POSITION_FOLLOWING,
      ).toBeTruthy()
    }
    expect(screen.getByLabelText('Folder')).toHaveProperty('value', '/srv/b')
    expect(screen.getByRole('button', { name: 'Save' })).toHaveProperty('disabled', false)
  })

  test("shows the scheduler's backup error until it clears", async () => {
    vi.useFakeTimers()
    let current = settings({
      backup: { dir: '/srv/b', interval: '24h', retain: '5', error: 'open /srv/b: no such file' },
    })
    const fetcher = vi.fn<typeof fetch>(async () => Response.json(current))
    render(DaemonSettings, { props: { part: 'backups', postFetch: fetcher } })
    await settle()
    expect(screen.getByText('Last backup failed: open /srv/b: no such file')).not.toBeNull()

    current = settings({ backup: { dir: '/srv/b', interval: '24h', retain: '5' } })
    window.dispatchEvent(new Event('focus'))
    await settle()
    expect(screen.queryByText(/Last backup failed/)).toBeNull()
  })

  test('shows a load failure and loads again on focus', async () => {
    vi.useFakeTimers()
    let fail = true
    const fetcher = vi.fn<typeof fetch>(async () =>
      fail ? new Response(null, { status: 500 }) : Response.json(settings()),
    )
    render(DaemonSettings, { props: { part: 'general', postFetch: fetcher } })
    await settle()
    expect(screen.getByText("Couldn't load the time zone.")).not.toBeNull()

    fail = false
    window.dispatchEvent(new Event('focus'))
    await settle()
    expect(screen.getByRole('button', { name: 'Time zone: Not set' })).not.toBeNull()
  })
})
