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

  test('saves a time zone and shows it at once', async () => {
    vi.useFakeTimers()
    const server = daemon(settings())
    render(DaemonSettings, {
      props: { part: 'general', postFetch: server.fetcher },
    })
    await settle()
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull()

    await fireEvent.click(screen.getByRole('button', { name: 'Time zone: UTC (default)' }))
    await fireEvent.input(screen.getByRole('combobox', { name: 'Time zone' }), {
      target: { value: 'Europe/Paris' },
    })
    await fireEvent.mouseDown(screen.getByRole('option', { name: /Europe\/Paris/ }))
    await settle()
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await settle()

    expect(server.puts).toEqual([{ timezone: 'Europe/Paris' }])
    expect(screen.getByRole('button', { name: 'Time zone: Europe/Paris' })).not.toBeNull()
    expect(screen.getByRole('status').textContent).toBe('Saved')
  })

  test('clears a configured time zone', async () => {
    vi.useFakeTimers()
    const server = daemon(settings({ timezone: 'Europe/Paris' }))
    render(DaemonSettings, { props: { part: 'general', postFetch: server.fetcher } })
    await settle()
    await fireEvent.click(screen.getByRole('button', { name: 'Time zone: Europe/Paris' }))
    await fireEvent.mouseDown(screen.getByRole('option', { name: 'UTC (default)' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await settle()
    expect(server.puts).toEqual([{ timezone: '' }])
  })

  test('displays and preserves a custom backup interval', async () => {
    vi.useFakeTimers()
    const server = daemon(settings({ backup: { dir: '/srv/backups', interval: '48h', retain: '720h' } }))
    render(DaemonSettings, { props: { part: 'backups', postFetch: server.fetcher } })
    await settle()
    expect(screen.getByRole('combobox', { name: 'How often: 48h' })).not.toBeNull()
    await fireEvent.input(screen.getByLabelText('Keep'), { target: { value: '7' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await settle()
    expect(server.puts).toEqual([{ backup: { dir: '/srv/backups', interval: '48h', keep: 7 } }])
  })

  test('saves a backup folder with a count and keeps an age rule until a number is set', async () => {
    vi.useFakeTimers()
    const server = daemon(
      settings({ backup: { dir: '/srv/kata-backups', interval: '24h', retain: '720h' } }),
    )
    render(DaemonSettings, { props: { part: 'backups', postFetch: server.fetcher } })
    await settle()

    expect(screen.getByText('Blank keeps backups for 30 days.')).not.toBeNull()
    const save = screen.getByRole('button', { name: 'Save' })
    expect(save).toHaveProperty('disabled', true)

    await fireEvent.click(screen.getByRole('combobox', { name: 'How often: Every day' }))
    await fireEvent.click(screen.getByRole('option', { name: 'Every week' }))
    await fireEvent.input(screen.getByLabelText('Keep'), { target: { value: '7' } })
    expect(screen.queryByText(/Blank keeps/)).toBeNull()

    await fireEvent.click(save)
    await settle()
    expect(server.puts).toEqual([
      { backup: { dir: '/srv/kata-backups', interval: '168h', keep: 7 } },
    ])
    expect(screen.getByLabelText('Keep')).toHaveProperty('value', '7')
    expect(screen.getByRole('status').textContent).toBe('Saved')
    expect(save).toHaveProperty('disabled', true)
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

  test.each([
    ['backup folder must be absolute', 'backup.dir', 'backups', '', true],
    ['invalid backup interval', 'backup.interval', '/srv/backups/new', '5m', false],
  ])('marks the refused field and keeps the draft: %s', async (message, field, folder, interval, folderInvalid) => {
    vi.useFakeTimers()
    render(DaemonSettings, {
      props: { part: 'backups', postFetch: refusing(message, field, settings({ backup: { dir: interval ? '/srv/backups' : '', interval, retain: '' } })) },
    })
    await settle()

    await fireEvent.input(screen.getByLabelText('Folder'), { target: { value: folder } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await settle()

    expect(
      screen.getByText(message.charAt(0).toUpperCase() + message.slice(1) + '.'),
    ).not.toBeNull()
    expect(screen.getByLabelText('Folder').getAttribute('aria-invalid') === 'true').toBe(folderInvalid)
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
    expect(screen.getByRole('button', { name: 'Time zone: UTC (default)' })).not.toBeNull()
  })
})
