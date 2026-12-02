import { cleanup, fireEvent, render, screen } from '@testing-library/svelte'
import { afterEach, describe, expect, test, vi } from 'vitest'

import type { DaemonSettings as Settings, DaemonSettingsInput } from '../lib/api/generated'
import DaemonSettings from './DaemonSettings.svelte'

function settings(patch: Partial<Settings> = {}): Settings {
  return {
    timezone: '',
    backup: { dir: '', interval: '', retain: '' },
    backup_locked: false,
    ...patch,
  }
}

async function settle(): Promise<void> {
  await vi.advanceTimersByTimeAsync(0)
}

// A daemon that applies each save and answers with the applied settings.
function daemon(initial: Settings) {
  let current = initial
  const puts: DaemonSettingsInput[] = []
  const fetcher = vi.fn<typeof fetch>(async (_input, init) => {
    if (init?.method === 'PUT') {
      const body = JSON.parse(String(init.body)) as DaemonSettingsInput
      puts.push(body)
      if (body.timezone !== undefined) current = { ...current, timezone: body.timezone }
      if (body.backup) {
        const { dir, interval, keep } = body.backup
        current = {
          ...current,
          backup: dir
            ? { dir, interval, retain: keep === undefined ? current.backup.retain : String(keep) }
            : { dir: '', interval: '', retain: '' },
        }
      }
    }
    return Response.json(current)
  })
  return { fetcher, puts }
}

function refusing(message: string, field: string, initial = settings()) {
  return vi.fn<typeof fetch>(async (_input, init) =>
    init?.method === 'PUT'
      ? Response.json(
          { status: 422, error: { code: 'validation', message, data: { field } } },
          { status: 422 },
        )
      : Response.json(initial),
  )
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

  test.each([
    ['set', '', 'Not set', 'Europe/Paris'],
    ['clear', 'Europe/Paris', 'Europe/Paris', ''],
  ])('%s a time zone', async (_name, initial, label, zone) => {
    vi.useFakeTimers()
    const server = daemon(settings({ timezone: initial }))
    render(DaemonSettings, { props: { part: 'general', postFetch: server.fetcher } })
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
  })

  test.each([
    ['24h', 'Every day', '168h'],
    ['48h', '48h', '48h'],
  ])(
    'saves a backup folder with a count and keeps an age rule until a number is set: %s',
    async (interval, label, savedInterval) => {
      vi.useFakeTimers()
      const server = daemon(
        settings({ backup: { dir: '/srv/kata-backups', interval, retain: '720h' } }),
      )
      render(DaemonSettings, { props: { part: 'backups', postFetch: server.fetcher } })
      await settle()

      expect(screen.getByText('Blank keeps backups for 30 days.')).not.toBeNull()
      const save = screen.getByRole('button', { name: 'Save' })
      expect(save).toHaveProperty('disabled', true)

      const intervalControl = screen.getByRole('combobox', { name: `How often: ${label}` })
      if (interval === '24h') {
        await fireEvent.click(intervalControl)
        await fireEvent.click(screen.getByRole('option', { name: 'Every week' }))
      }
      await fireEvent.input(screen.getByLabelText('Keep'), { target: { value: '7' } })
      expect(screen.queryByText(/Blank keeps/)).toBeNull()

      await fireEvent.click(save)
      await settle()
      expect(server.puts).toEqual([
        { backup: { dir: '/srv/kata-backups', interval: savedInterval, keep: 7 } },
      ])
      expect(screen.getByLabelText('Keep')).toHaveProperty('value', '7')
      expect(screen.getByRole('status').textContent).toBe('Saved')
      expect(save).toHaveProperty('disabled', true)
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

  test('reports a saved time zone change and nothing else', async () => {
    vi.useFakeTimers()
    const onSaved = vi.fn()
    const server = daemon(settings())
    render(DaemonSettings, { props: { part: 'general', postFetch: server.fetcher, onSaved } })
    await settle()
    await fireEvent.click(screen.getByRole('button', { name: 'Time zone: Not set' }))
    await fireEvent.mouseDown(screen.getByRole('option', { name: /^UTC/ }))
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await settle()
    expect(onSaved).toHaveBeenCalledTimes(1)

    cleanup()
    const backupSaved = vi.fn()
    const backupServer = daemon(
      settings({ backup: { dir: '/srv/kata-backups', interval: '24h', retain: '5' } }),
    )
    render(DaemonSettings, {
      props: {
        part: 'backups',
        postFetch: backupServer.fetcher,
        onSaved: backupSaved,
      },
    })
    await settle()
    await fireEvent.input(screen.getByLabelText('Keep'), { target: { value: '9' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await settle()
    expect(backupServer.puts).toHaveLength(1)
    expect(backupSaved).not.toHaveBeenCalled()
  })

  test('a blank folder turns backups off', async () => {
    vi.useFakeTimers()
    const server = daemon(
      settings({ backup: { dir: '/srv/kata-backups', interval: '6h', retain: '3' } }),
    )
    render(DaemonSettings, { props: { part: 'backups', postFetch: server.fetcher } })
    await settle()

    await fireEvent.input(screen.getByLabelText('Folder'), { target: { value: '' } })
    expect(screen.getByLabelText('Keep')).toHaveProperty('disabled', true)
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await settle()
    expect(server.puts).toEqual([{ backup: { dir: '', interval: '' } }])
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

  test('marks the refused folder and keeps the draft', async () => {
    vi.useFakeTimers()
    const message = 'backup folder must be absolute'
    const folder = 'backups'
    render(DaemonSettings, {
      props: {
        part: 'backups',
        postFetch: refusing(
          message,
          'backup.dir',
          settings({ backup: { dir: '', interval: '', retain: '' } }),
        ),
      },
    })
    await settle()

    await fireEvent.input(screen.getByLabelText('Folder'), { target: { value: folder } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await settle()

    expect(
      screen.getByText(message.charAt(0).toUpperCase() + message.slice(1) + '.'),
    ).not.toBeNull()
    expect(screen.getByLabelText('Folder').getAttribute('aria-invalid')).toBe('true')
    expect(screen.getByLabelText('Folder')).toHaveProperty('value', folder)
    expect(screen.getByRole('button', { name: 'Save' })).toHaveProperty('disabled', false)
  })

  test('reports a save the server could not finish', async () => {
    vi.useFakeTimers()
    const fetcher = vi.fn<typeof fetch>(async (_input, init) =>
      init?.method === 'PUT' ? new Response(null, { status: 500 }) : Response.json(settings()),
    )
    render(DaemonSettings, { props: { part: 'backups', postFetch: fetcher } })
    await settle()
    await fireEvent.input(screen.getByLabelText('Folder'), { target: { value: '/srv/b' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await settle()
    expect(screen.getByText("Couldn't save. Try again.")).not.toBeNull()
    expect(screen.getByLabelText('Folder')).toHaveProperty('value', '/srv/b')
  })

  test('shows a load failure and tries again', async () => {
    vi.useFakeTimers()
    let fail = true
    const fetcher = vi.fn<typeof fetch>(async () =>
      fail ? new Response(null, { status: 500 }) : Response.json(settings()),
    )
    render(DaemonSettings, { props: { part: 'general', postFetch: fetcher } })
    await settle()
    expect(screen.getByText("Couldn't load the time zone.")).not.toBeNull()

    fail = false
    await fireEvent.click(screen.getByRole('button', { name: 'Try again' }))
    await settle()
    expect(screen.getByRole('button', { name: 'Time zone: Not set' })).not.toBeNull()
  })
})
