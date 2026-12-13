import { beforeEach, describe, expect, it, vi } from 'vitest'

import {
  authenticationModeStorageKey,
  clearSessionCredentials,
  consumeLaunchFragment,
  exchangeLoginToken,
  loadLoginID,
  loadSessionCredentials,
  openLocalSession,
  openTrustedProxySession,
  selectAuthenticationMode,
} from './session'
import { requestURL } from '../../test/fetch'

describe('browser session bootstrap', () => {
  beforeEach(() => {
    history.replaceState(null, '', '/kata')
  })

  it('logs in when randomUUID is unavailable', async () => {
    const randomUUID = vi.spyOn(crypto, 'randomUUID').mockImplementation(() => {
      throw new Error('randomUUID unavailable')
    })
    const fetcher = vi.fn(
      async () =>
        new Response(
          JSON.stringify({
            session: 'session',
            csrf: 'csrf',
            return_path: '/kata',
            writable: true,
            updates: 'sse',
            actor_policy: 'identity',
          }),
          { status: 200 },
        ),
    )
    try {
      await exchangeLoginToken('bearer', '/kata', fetcher, sessionStorage)
      expect(loadLoginID(sessionStorage)).toBeTruthy()
    } finally {
      randomUUID.mockRestore()
    }
  })

  it('keeps the login id through automatic renewal and changes it on interactive login', async () => {
    const fetcher = vi.fn(
      async () =>
        new Response(
          JSON.stringify({
            session: 'session',
            csrf: 'csrf',
            return_path: '/kata',
            writable: true,
            updates: 'sse',
            actor_policy: 'identity',
          }),
          { status: 200 },
        ),
    )
    await openLocalSession('/kata', fetcher, sessionStorage)
    expect(loadLoginID(sessionStorage)).toBeUndefined()
    await exchangeLoginToken('bearer', '/kata', fetcher, sessionStorage)
    const first = loadLoginID(sessionStorage)
    expect(first).toBeTruthy()
    clearSessionCredentials(sessionStorage)
    await openLocalSession('/kata', fetcher, sessionStorage)
    expect(loadLoginID(sessionStorage)).toBe(first)
    clearSessionCredentials(sessionStorage)
    await openTrustedProxySession('/kata', fetcher, sessionStorage)
    expect(loadLoginID(sessionStorage)).toBe(first)
    await exchangeLoginToken('bearer', '/kata', fetcher, sessionStorage)
    expect(loadLoginID(sessionStorage)).not.toBe(first)
  })

  it('bootstraps a direct local tab without a launch fragment', async () => {
    const fetcher = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      expect(requestURL(input)).toBe('/api/v1/ui/session/local')
      expect(init?.credentials).toBe('same-origin')
      expect(init?.redirect).toBe('error')
      expect(init?.body).toBe(JSON.stringify({ return_path: '/kata' }))
      return new Response(
        JSON.stringify({
          session: 'local-session',
          csrf: 'local-csrf',
          return_path: '/kata',
          writable: true,
          updates: 'sse',
          actor_policy: 'request',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      )
    })

    const result = await openLocalSession('/kata', fetcher, sessionStorage)

    expect(result?.kind).toBe('authenticated')
    expect(loadSessionCredentials(sessionStorage)).toEqual({
      session: 'local-session',
      csrf: 'local-csrf',
    })
  })

  it('leaves unavailable direct local bootstrap unauthenticated', async () => {
    const result = await openLocalSession(
      '/kata',
      vi.fn(async () => new Response('', { status: 404 })),
      sessionStorage,
    )

    expect(result).toBeUndefined()
    expect(loadSessionCredentials(sessionStorage)).toBeUndefined()
  })

  it('exchanges a trusted proxy principal for a browser session', async () => {
    const fetcher = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      expect(requestURL(input)).toBe('/api/v1/ui/session/proxy')
      expect(init?.credentials).toBe('same-origin')
      expect(init?.redirect).toBe('error')
      return new Response(
        JSON.stringify({
          session: 'proxy-session',
          csrf: 'proxy-csrf',
          return_path: '/kata',
          writable: true,
          updates: 'sse',
          actor_policy: 'identity',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      )
    })

    const result = await openTrustedProxySession('/kata', fetcher, sessionStorage)

    expect(result.kind).toBe('authenticated')
    expect(result.capabilities.actorPolicy).toBe('identity')
    expect(loadSessionCredentials(sessionStorage)?.session).toBe('proxy-session')
  })

  it('never persists a bearer used for interactive login', async () => {
    const fetcher = vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      expect(init?.redirect).toBe('error')
      return new Response(
        JSON.stringify({
          session: 'login-session',
          csrf: 'login-csrf',
          return_path: '/kata?scope=01HZNQ7VFPK1XGD8R5MABCD4EX&label=ready',
          writable: true,
          updates: 'sse',
          actor_policy: 'identity',
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      )
    })

    await exchangeLoginToken(
      'direct-bearer-value',
      '/kata?scope=01HZNQ7VFPK1XGD8R5MABCD4EX&label=ready',
      fetcher,
      sessionStorage,
    )

    const persisted = JSON.stringify(sessionStorage)
    expect(persisted).toContain('login-session')
    expect(persisted).not.toContain('direct-bearer-value')
    expect(fetcher).toHaveBeenCalledTimes(1)
  })

  it('rejects an expired scoped session before persisting browser authority', async () => {
    const fetcher = vi.fn(
      async () =>
        new Response(
          JSON.stringify({
            session: 'expired-session',
            csrf: 'expired-csrf',
            return_path: '/kata',
            writable: true,
            updates: 'poll',
            actor_policy: 'identity',
            scope: {
              kind: 'issue_subtree',
              project_uid: '01HZNQ7VFPK1XGD8R5MABCD4EX',
              root_issue_uid: '01HZNQ7VFPK1XGD8R5MABCD5YZ',
            },
            expires_at: '2000-01-01T00:00:00Z',
            allowed_actions: ['issue.read'],
            close_requires_evidence: true,
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        ),
    )

    await expect(
      exchangeLoginToken('direct-bearer-value', '/kata', fetcher, sessionStorage),
    ).rejects.toThrow('Login failed')
    expect(loadSessionCredentials(sessionStorage)).toBeUndefined()
  })

  it('preserves a login return path without putting credentials in the URL', async () => {
    history.replaceState(
      null,
      '',
      '/kata#login=1&return_path=%2Fkata%3Fscope%3D01HZNQ7VFPK1XGD8R5MABCD4EX%26owner%3Duser-a',
    )

    const result = consumeLaunchFragment(window.location, history.replaceState.bind(history))

    expect(result).toEqual({
      kind: 'login',
      returnPath: '/kata?scope=01HZNQ7VFPK1XGD8R5MABCD4EX&owner=user-a',
    })
    expect(window.location.hash).toBe('')
  })

  it.each([
    ['/kata?issue=example#abc4', '/kata?issue=example%23abc4'],
    ['/kata?issue=01J00000000000000000000001#comments', '/kata?issue=01J00000000000000000000001'],
    ['/kata?scope=example&issue=abc4#top', '/kata?scope=example&issue=abc4'],
  ])('handles issue fragment in %s', (url, expected) => {
    history.replaceState(null, '', url)
    expect(consumeLaunchFragment(window.location, history.replaceState.bind(history))).toEqual({
      kind: 'none',
      returnPath: expected,
    })
    expect(window.location.pathname + window.location.search).toBe(expected)
  })

  it('consumes an explicit daemon launch target before routing', () => {
    history.replaceState(null, '', '/kata#daemon=example-remote')

    expect(consumeLaunchFragment(window.location, history.replaceState.bind(history))).toEqual({
      kind: 'none',
      returnPath: '/kata',
      daemonID: 'example-remote',
    })
    expect(window.location.hash).toBe('')
  })

  it('consumes direct-target launch state before routing', () => {
    history.replaceState(null, '', '/kata#direct=1')

    expect(consumeLaunchFragment(window.location, history.replaceState.bind(history))).toEqual({
      kind: 'none',
      returnPath: '/kata',
      directTarget: true,
    })
    expect(window.location.hash).toBe('')

    expect(consumeLaunchFragment(window.location, history.replaceState.bind(history))).toEqual({
      kind: 'none',
      returnPath: '/kata',
      directTarget: true,
    })
  })

  it('clears retained direct mode for an explicit gateway launch', () => {
    history.replaceState(null, '', '/kata#direct=1')
    consumeLaunchFragment(window.location, history.replaceState.bind(history))
    history.replaceState(null, '', '/kata#daemon=example-remote')

    expect(consumeLaunchFragment(window.location, history.replaceState.bind(history))).toEqual({
      kind: 'none',
      returnPath: '/kata',
      daemonID: 'example-remote',
    })
    expect(consumeLaunchFragment(window.location, history.replaceState.bind(history))).toEqual({
      kind: 'none',
      returnPath: '/kata',
    })
  })

  it('keeps the explicitly selected authentication mechanism tab-local', () => {
    expect(selectAuthenticationMode({ kind: 'login', returnPath: '/kata' }, sessionStorage)).toBe(
      'login',
    )
    expect(sessionStorage.getItem(authenticationModeStorageKey)).toBe('login')
    expect(selectAuthenticationMode({ kind: 'none', returnPath: '/kata' }, sessionStorage)).toBe(
      'login',
    )
  })
})
