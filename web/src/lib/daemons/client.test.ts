import { describe, expect, test, vi } from 'vitest'

import { AuthenticationRequiredError } from '../auth/session'
import { createDaemonFetch, fetchWebDaemons, rosterUnavailable } from './client'
import { requestURL } from '../../test/fetch'

describe('web daemon transport', () => {
  test('pins ordinary API requests to the selected daemon proxy', async () => {
    const upstream = vi.fn<typeof fetch>(async () => new Response('{}'))
    const fetcher = createDaemonFetch(() => 'example-remote', upstream)

    await fetcher('/api/v1/ui/snapshot?view=all-open', {
      headers: { 'If-None-Match': '"snapshot-1"' },
    })

    const [input, init] = upstream.mock.calls[0]!
    const request = new Request(input, init)
    expect(new URL(request.url).pathname).toBe('/api/v1/ui/proxy/api/v1/ui/snapshot')
    expect(new URL(request.url).search).toBe('?view=all-open')
    expect(request.headers.get('X-Kata-Web-Daemon')).toBe('example-remote')
    expect(request.headers.get('If-None-Match')).toBe('"snapshot-1"')
  })

  test('forwards mutation bodies through the selected daemon proxy', async () => {
    const upstream = vi.fn<typeof fetch>(async () => new Response('{}'))
    const fetcher = createDaemonFetch(() => 'example-local', upstream)

    await fetcher('/api/v1/projects', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ name: 'example-project' }),
    })

    const [input, init] = upstream.mock.calls[0]!
    const request = new Request(input, init)
    expect(request.method).toBe('POST')
    expect(request.headers.get('X-Kata-Web-Daemon')).toBe('example-local')
    await expect(request.json()).resolves.toEqual({ name: 'example-project' })
  })

  test('leaves gateway session and roster requests on the browser origin', async () => {
    const upstream = vi.fn<typeof fetch>(async () => new Response('{}'))
    const fetcher = createDaemonFetch(() => 'example-remote', upstream)

    await fetcher('/api/v1/ui/daemons')
    await fetcher('/api/v1/ui/session/local', { method: 'POST' })

    const paths = upstream.mock.calls.map(
      ([request]) =>
        new URL(request instanceof Request ? request.url : String(request), window.location.origin)
          .pathname,
    )
    expect(paths).toEqual(['/api/v1/ui/daemons', '/api/v1/ui/session/local'])
  })

  test('keeps browser telemetry on the serving daemon', async () => {
    const upstream = vi.fn<typeof fetch>(async () => new Response('{}'))
    const fetcher = createDaemonFetch(() => 'example-remote', upstream)

    await fetcher('/api/v1/ui/telemetry', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ event: 'app_opened' }),
    })

    const [input, init] = upstream.mock.calls[0]!
    expect(new URL(requestURL(input), window.location.origin).pathname).toBe('/api/v1/ui/telemetry')
    expect(new Headers(init?.headers).get('X-Kata-Web-Daemon')).toBeNull()
  })

  test('keeps credential audit on the source daemon', async () => {
    const upstream = vi.fn<typeof fetch>(async () => new Response('{}'))
    const fetcher = createDaemonFetch(() => 'example-remote', upstream)

    await fetcher('/api/v1/tokens')

    const [input, init] = upstream.mock.calls[0]!
    const request = new Request(new URL(requestURL(input), window.location.origin), init)
    expect(new URL(request.url).pathname).toBe('/api/v1/tokens')
    expect(request.headers.has('X-Kata-Web-Daemon')).toBe(false)
  })

  test('keeps team and visibility administration on the browser origin with a daemon selected', async () => {
    const upstream = vi.fn<typeof fetch>(async () => new Response('{}'))
    const fetcher = createDaemonFetch(() => 'example-remote', upstream)
    const paths = [
      '/api/v1/teams',
      '/api/v1/teams/team-one/members/member-one',
      '/api/v1/projects/7/access',
    ]
    for (const path of paths) await fetcher(path, { method: 'PUT' })
    expect(
      upstream.mock.calls.map(([input, init]) => {
        const request = new Request(new URL(requestURL(input), window.location.origin), init)
        expect(request.headers.has('X-Kata-Web-Daemon')).toBe(false)
        return new URL(request.url).pathname
      }),
    ).toEqual(paths)
  })

  test.each(['federation', 'issue-sync/github'])(
    'keeps scoped project %s status on the source origin with a daemon selected',
    async (kind) => {
      const upstream = vi.fn<typeof fetch>(async () => new Response('{}'))
      const fetcher = createDaemonFetch(() => 'example-remote', upstream)
      await fetcher(`/api/v1/projects/7/${kind}/status`)
      const [input, init] = upstream.mock.calls[0]!
      const request = new Request(new URL(requestURL(input), window.location.origin), init)
      expect(new URL(request.url).pathname).toBe(`/api/v1/projects/7/${kind}/status`)
      expect(request.headers.has('X-Kata-Web-Daemon')).toBe(false)
    },
  )

  test('keeps GitHub import on the serving daemon', async () => {
    const upstream = vi.fn<typeof fetch>(async () => new Response('{}'))
    const fetcher = createDaemonFetch(() => 'example-local', upstream)
    await fetcher('/api/v1/ui/github-import')
    for (const [input, init] of upstream.mock.calls) {
      const request = new Request(new URL(requestURL(input), window.location.origin), init)
      expect(new URL(request.url).pathname).not.toContain('/ui/proxy/')
      expect(request.headers.has('X-Kata-Web-Daemon')).toBe(false)
    }
  })

  test('accepts only a sanitized daemon roster', async () => {
    const fetcher = vi.fn(async () =>
      Response.json({
        daemons: [
          {
            id: 'example-local',
            url: '',
            default: true,
            auth: 'none',
            health: 'connected',
          },
          {
            id: 'example-remote',
            url: 'https://daemon.example',
            default: false,
            auth: 'token',
            health: 'auth_required',
            hint: 'check credentials',
          },
          {
            id: 'example-legacy',
            url: 'https://daemon.example',
            default: false,
            auth: 'none',
            health: 'upgrade_required',
            hint: 'daemon does not support the Kata web UI',
          },
        ],
      }),
    )

    await expect(fetchWebDaemons(fetcher, new AbortController().signal)).resolves.toEqual({
      daemons: [
        expect.objectContaining({ id: 'example-local', default: true, health: 'connected' }),
        expect.objectContaining({ id: 'example-remote', auth: 'token', health: 'auth_required' }),
        expect.objectContaining({ id: 'example-legacy', health: 'upgrade_required' }),
      ],
      repositoryLinkingAllowed: false,
    })
  })

  test('sends the selected daemon with the roster request', async () => {
    const fetcher = vi.fn<typeof fetch>(async () =>
      Response.json({
        daemons: [{ id: 'hub', url: '', default: true, auth: 'none', health: 'down' }],
      }),
    )
    await fetchWebDaemons(fetcher, new AbortController().signal, 'hub')
    expect(new Headers(fetcher.mock.calls[0]?.[1]?.headers).get('X-Kata-Web-Daemon')).toBe('hub')
  })

  test('retains explicit native local authority and treats absent local metadata as remote', async () => {
    const fetcher = vi.fn(async () =>
      Response.json({
        daemons: [
          {
            id: 'owner-target',
            url: '',
            default: true,
            auth: 'none',
            health: 'connected',
            local: true,
          },
          {
            id: 'other-target',
            url: 'https://daemon.example',
            default: false,
            auth: 'token',
            health: 'connected',
          },
        ],
      }),
    )
    const { daemons } = await fetchWebDaemons(fetcher, new AbortController().signal)
    expect(daemons[0]).toMatchObject({ local: true })
    expect(daemons[1]).toMatchObject({ local: false })
  })

  test.each([
    [true, true],
    [false, false],
    [undefined, false],
  ])('reads repository linking permission %s from the roster', async (allowed, expected) => {
    const fetcher = vi.fn(async () =>
      Response.json({
        daemons: [{ id: 'hub', url: '', default: true, auth: 'none', health: 'connected' }],
        ...(allowed === undefined ? {} : { repository_linking_allowed: allowed }),
      }),
    )
    await expect(fetchWebDaemons(fetcher, new AbortController().signal)).resolves.toMatchObject({
      repositoryLinkingAllowed: expected,
    })
  })

  test('rejects a non-boolean repository linking permission', async () => {
    const fetcher = vi.fn(async () =>
      Response.json({
        daemons: [{ id: 'hub', url: '', default: true, auth: 'none', health: 'connected' }],
        repository_linking_allowed: 'yes',
      }),
    )
    await expect(fetchWebDaemons(fetcher, new AbortController().signal)).rejects.toThrow(
      rosterUnavailable,
    )
  })

  test('classifies authentication-required roster responses', async () => {
    const fetcher = vi.fn(async () => new Response('', { status: 401 }))

    await expect(fetchWebDaemons(fetcher, new AbortController().signal)).rejects.toBeInstanceOf(
      AuthenticationRequiredError,
    )
  })
})
