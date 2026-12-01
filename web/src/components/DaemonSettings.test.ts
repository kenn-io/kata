import { cleanup, fireEvent, render, screen } from '@testing-library/svelte'
import { afterEach, describe, expect, test, vi } from 'vitest'

import type { DaemonSettings as Settings } from '../lib/api/generated'
import DaemonSettings from './DaemonSettings.svelte'

function settings(patch: Partial<Settings> = {}): Settings {
  return {
    timezone: '',
    backup: { dir: '', interval: '', retain: '' },
    backup_locked: false,
    can_change: true,
    ...patch,
  }
}

async function settle(): Promise<void> {
  await vi.advanceTimersByTimeAsync(0)
}

function daemon(initial: Settings) {
  let current = initial
  let next: Settings | undefined
  const puts: unknown[] = []
  const fetcher = vi.fn<typeof fetch>(async (_input, init) => {
    if (init?.method === 'PUT') {
      puts.push(JSON.parse(String(init.body)))
      return new Response(null, { status: 202 })
    }
    return Response.json(current)
  })
  return {
    fetcher,
    puts,
    // The restarted daemon reports these on its next read.
    restartInto(settings: Settings) {
      next = settings
    },
    restart() {
      if (next) current = next
    },
  }
}

describe('DaemonSettings', () => {
  afterEach(() => {
    cleanup()
    vi.unstubAllGlobals()
    vi.useRealTimers()
  })

  test('saves a time zone, waits for the restart, and shows the saved zone', async () => {
    vi.useFakeTimers()
    const confirm = vi.fn(() => true)
    vi.stubGlobal('confirm', confirm)
    const server = daemon(settings())
    render(DaemonSettings, {
      props: { part: 'general', postFetch: server.fetcher },
    })
    await settle()
    expect(screen.queryByRole('button', { name: 'Save and restart' })).toBeNull()

    await fireEvent.click(screen.getByRole('button', { name: 'Time zone: UTC (default)' }))
    await fireEvent.input(screen.getByRole('combobox', { name: 'Time zone' }), {
      target: { value: 'Europe/Paris' },
    })
    await fireEvent.mouseDown(screen.getByRole('option', { name: /Europe\/Paris/ }))
    await settle()
    server.restartInto(settings({ timezone: 'Europe/Paris' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Save and restart' }))
    await settle()

    expect(confirm).toHaveBeenCalledWith(
      'Save and restart this server? Everyone using it disconnects briefly.',
    )
    expect(server.puts).toEqual([{ timezone: 'Europe/Paris' }])
    expect(screen.getByRole('button', { name: 'Restarting…' })).toHaveProperty('disabled', true)

    // The old daemon still answers with the old zone until it restarts.
    await vi.advanceTimersByTimeAsync(2000)
    expect(screen.getByRole('button', { name: 'Restarting…' })).not.toBeNull()

    server.restart()
    await vi.advanceTimersByTimeAsync(2000)
    expect(screen.getByRole('button', { name: 'Time zone: Europe/Paris' })).not.toBeNull()
    expect(screen.getByRole('status').textContent).toBe('Saved')
    expect(screen.queryByRole('button', { name: /Restarting/ })).toBeNull()
  })

  test('saves a backup folder with a count and keeps an age rule until a number is set', async () => {
    vi.useFakeTimers()
    vi.stubGlobal('confirm', () => true)
    const server = daemon(
      settings({ backup: { dir: '/srv/kata-backups', interval: '24h', retain: '720h' } }),
    )
    render(DaemonSettings, { props: { part: 'backups', postFetch: server.fetcher } })
    await settle()

    expect(screen.getByText('Blank keeps backups for 30 days.')).not.toBeNull()
    const save = screen.getByRole('button', { name: 'Save and restart' })
    expect(save).toHaveProperty('disabled', true)

    await fireEvent.click(screen.getByRole('combobox', { name: 'How often: Every day' }))
    await fireEvent.click(screen.getByRole('option', { name: 'Every week' }))
    await fireEvent.input(screen.getByLabelText('Keep'), { target: { value: '7' } })
    expect(screen.queryByText(/Blank keeps/)).toBeNull()

    server.restartInto(
      settings({ backup: { dir: '/srv/kata-backups', interval: '168h', retain: '7' } }),
    )
    server.restart()
    await fireEvent.click(save)
    await settle()
    expect(server.puts).toEqual([
      { backup: { dir: '/srv/kata-backups', interval: '168h', keep: 7 } },
    ])
    await vi.advanceTimersByTimeAsync(2000)
    expect(screen.getByLabelText('Keep')).toHaveProperty('value', '7')
    expect(screen.getByRole('status').textContent).toBe('Saved')
  })

  test('a blank folder turns backups off', async () => {
    vi.useFakeTimers()
    vi.stubGlobal('confirm', () => true)
    const server = daemon(
      settings({ backup: { dir: '/srv/kata-backups', interval: '6h', retain: '3' } }),
    )
    render(DaemonSettings, { props: { part: 'backups', postFetch: server.fetcher } })
    await settle()

    await fireEvent.input(screen.getByLabelText('Folder'), { target: { value: '' } })
    expect(screen.getByLabelText('Keep')).toHaveProperty('disabled', true)
    await fireEvent.click(screen.getByRole('button', { name: 'Save and restart' }))
    await settle()
    expect(server.puts).toEqual([{ backup: { dir: '', interval: '' } }])
  })

  test.each([
    [{ backup_locked: true }, "Set by this server's environment."],
    [{ can_change: false }, "This server can't restart itself from here."],
  ])('disables the rows when %o', async (patch, note) => {
    vi.useFakeTimers()
    const server = daemon(
      settings({ ...patch, backup: { dir: '/srv/b', interval: '24h', retain: '' } }),
    )
    render(DaemonSettings, { props: { part: 'backups', postFetch: server.fetcher } })
    await settle()

    expect(screen.getByText(note)).not.toBeNull()
    expect(screen.getByLabelText('Folder')).toHaveProperty('disabled', true)
    expect(screen.getByLabelText('Keep')).toHaveProperty('disabled', true)
    expect(screen.queryByRole('button', { name: 'Save and restart' })).toBeNull()
  })

  test('shows a refused folder without restarting', async () => {
    vi.useFakeTimers()
    vi.stubGlobal('confirm', () => true)
    const fetcher = vi.fn<typeof fetch>(async (_input, init) =>
      init?.method === 'PUT'
        ? Response.json(
            {
              status: 422,
              error: {
                code: 'validation',
                message: 'backup folder must be absolute',
                data: { field: 'backup.dir' },
              },
            },
            { status: 422 },
          )
        : Response.json(settings()),
    )
    render(DaemonSettings, { props: { part: 'backups', postFetch: fetcher } })
    await settle()

    await fireEvent.input(screen.getByLabelText('Folder'), { target: { value: 'backups' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save and restart' }))
    await settle()

    expect(screen.getByText('Backup folder must be absolute.')).not.toBeNull()
    expect(screen.getByLabelText('Folder').getAttribute('aria-invalid')).toBe('true')
    expect(screen.getByRole('button', { name: 'Save and restart' })).not.toBeNull()
  })

  test('does not mark the folder invalid for another validation error', async () => {
    vi.useFakeTimers()
    vi.stubGlobal('confirm', () => true)
    const fetcher = vi.fn<typeof fetch>(async (_input, init) =>
      init?.method === 'PUT'
        ? Response.json(
            {
              status: 422,
              error: {
                code: 'validation',
                message: 'invalid backup interval',
                data: { field: 'backup.interval' },
              },
            },
            { status: 422 },
          )
        : Response.json(settings()),
    )
    render(DaemonSettings, { props: { part: 'backups', postFetch: fetcher } })
    await settle()
    await fireEvent.input(screen.getByLabelText('Folder'), { target: { value: '/srv/b' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save and restart' }))
    await settle()
    expect(screen.getByText('Invalid backup interval.')).not.toBeNull()
    expect(screen.getByLabelText('Folder').getAttribute('aria-invalid')).not.toBe('true')
  })

  test('reports a daemon that does not come back', async () => {
    vi.useFakeTimers()
    vi.stubGlobal('confirm', () => true)
    const server = daemon(settings())
    render(DaemonSettings, {
      props: { part: 'backups', postFetch: server.fetcher },
    })
    await settle()

    await fireEvent.input(screen.getByLabelText('Folder'), { target: { value: '/srv/b' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save and restart' }))
    await vi.advanceTimersByTimeAsync(122_000)

    expect(screen.getByText("Couldn't reconnect. Refresh this page and try again.")).not.toBeNull()
  })

  test('reports a rejected restart without waiting for the timeout', async () => {
    vi.useFakeTimers()
    vi.stubGlobal('confirm', () => true)
    const server = daemon(settings())
    render(DaemonSettings, { props: { part: 'backups', postFetch: server.fetcher } })
    await settle()
    await fireEvent.input(screen.getByLabelText('Folder'), { target: { value: '/srv/b' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save and restart' }))
    await settle()
    server.restartInto(settings({ restart_error: 'Restart failed.' }))
    server.restart()
    await vi.advanceTimersByTimeAsync(2000)
    expect(screen.getByText('Restart failed.')).not.toBeNull()
    expect(screen.queryByRole('button', { name: 'Restarting…' })).toBeNull()
  })

  test('shows a load failure', async () => {
    vi.useFakeTimers()
    const fetcher = vi.fn<typeof fetch>(async () => new Response(null, { status: 500 }))
    render(DaemonSettings, { props: { part: 'general', postFetch: fetcher } })
    await settle()
    expect(screen.getByText("Couldn't load the time zone.")).not.toBeNull()
  })
})
