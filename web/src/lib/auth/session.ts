import { applicationRequest, applicationRoutePath } from '../applicationBase'
import { validUID } from '../router'
import { assertValidIssueScopedCapabilities } from './scopedAuthority'

export const sessionStorageKey = 'kata.web.session.v1'
export const authenticationModeStorageKey = 'kata.web.authentication-mode.v1'
const directTargetStorageKey = 'kata.web.direct-target.v1'

export type AuthenticationMode = 'login'

export class AuthenticationRequiredError extends Error {
  constructor(
    message: string,
    readonly authenticationTransitioned = false,
  ) {
    super(message)
    this.name = 'AuthenticationRequiredError'
  }
}

export function isAuthenticationRequiredError(error: unknown): boolean {
  return (
    error instanceof AuthenticationRequiredError ||
    (error instanceof Error && error.name === 'AuthenticationRequiredError')
  )
}

export interface SessionCredentials {
  session: string
  csrf: string
}

export interface SessionCapabilities {
  writable: boolean
  updates: 'sse' | 'poll'
  actorPolicy: string
}

export interface AuthenticatedSession {
  kind: 'authenticated'
  credentials: SessionCredentials
  capabilities: SessionCapabilities
  returnPath: string
}

export type LaunchState = {
  kind: 'login' | 'none'
  returnPath: string
  daemonID?: string
  directTarget?: boolean
}

export function selectAuthenticationMode(
  launch: LaunchState,
  storage: Storage = sessionStorage,
): AuthenticationMode | undefined {
  if (launch.kind === 'login') {
    storage.setItem(authenticationModeStorageKey, 'login')
    return 'login'
  }
  const stored = storage.getItem(authenticationModeStorageKey)
  return stored === 'login' ? stored : undefined
}

interface SessionResponse {
  session: string
  csrf: string
  return_path: string
  writable: boolean
  updates: 'sse' | 'poll'
  actor_policy: string
  scope?: unknown
  expires_at?: unknown
  allowed_actions?: unknown
  close_requires_evidence?: unknown
}

export function consumeLaunchFragment(
  location: Location,
  replaceState: History['replaceState'],
  storage: Storage = sessionStorage,
): LaunchState {
  let currentPath = location.pathname + location.search
  const query = new URLSearchParams(location.search)
  const issue = query.get('issue')
  const joinIssue =
    !!location.hash &&
    !location.hash.includes('=') &&
    !!issue &&
    !issue.includes('#') &&
    !validUID(issue) &&
    !query.has('scope')
  if (joinIssue || !location.hash) {
    if (joinIssue) {
      query.set('issue', `${issue}${location.hash}`)
      currentPath = `${location.pathname}?${query.toString()}`
      replaceState(null, '', currentPath)
    }
    return {
      kind: 'none',
      returnPath: currentPath,
      ...(storage.getItem(directTargetStorageKey) === '1' ? { directTarget: true } : {}),
    }
  }

  const fragment = new URLSearchParams(location.hash.slice(1))
  replaceState(null, '', currentPath)
  const returnPath = normalizeReturnPath(fragment.get('return_path'), currentPath)
  const daemonID = fragment.get('daemon')?.trim()
  if (fragment.has('direct')) {
    if (fragment.get('direct') === '1') storage.setItem(directTargetStorageKey, '1')
    else storage.removeItem(directTargetStorageKey)
  } else if (daemonID) {
    storage.removeItem(directTargetStorageKey)
  }
  const target = {
    ...(daemonID ? { daemonID } : {}),
    ...(storage.getItem(directTargetStorageKey) === '1' ? { directTarget: true } : {}),
  }
  if (fragment.get('login') === '1') {
    return { kind: 'login', returnPath, ...target }
  }
  return { kind: 'none', returnPath: currentPath, ...target }
}

export async function openLocalSession(
  returnPath: string,
  fetcher: typeof fetch = fetch,
  storage: Storage = sessionStorage,
): Promise<AuthenticatedSession | undefined> {
  const response = await fetcher(applicationRequest('/api/v1/ui/session/local'), {
    method: 'POST',
    credentials: 'same-origin',
    redirect: 'error',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ return_path: normalizeReturnPath(returnPath, applicationRoutePath()) }),
  })
  if ([401, 403, 404].includes(response.status)) return undefined
  return acceptSessionResponse(response, storage, 'Local authorization failed')
}

export async function openTrustedProxySession(
  returnPath: string,
  fetcher: typeof fetch = fetch,
  storage: Storage = sessionStorage,
): Promise<AuthenticatedSession> {
  const response = await fetcher(applicationRequest('/api/v1/ui/session/proxy'), {
    method: 'POST',
    credentials: 'same-origin',
    redirect: 'error',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ return_path: normalizeReturnPath(returnPath, applicationRoutePath()) }),
  })
  return acceptSessionResponse(response, storage, 'Trusted proxy authorization failed')
}

export async function exchangeLoginToken(
  token: string,
  returnPath: string,
  fetcher: typeof fetch = fetch,
  storage: Storage = sessionStorage,
): Promise<AuthenticatedSession> {
  const response = await fetcher(applicationRequest('/api/v1/ui/session/login'), {
    method: 'POST',
    credentials: 'same-origin',
    redirect: 'error',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      token,
      return_path: normalizeReturnPath(returnPath, applicationRoutePath()),
    }),
  })
  return acceptSessionResponse(response, storage, 'Login failed')
}

export function loadSessionCredentials(
  storage: Storage = sessionStorage,
): SessionCredentials | undefined {
  const raw = storage.getItem(sessionStorageKey)
  if (!raw) return undefined
  try {
    const parsed = JSON.parse(raw) as Partial<SessionCredentials>
    if (
      typeof parsed.session === 'string' &&
      parsed.session &&
      typeof parsed.csrf === 'string' &&
      parsed.csrf
    ) {
      return { session: parsed.session, csrf: parsed.csrf }
    }
  } catch {
    // Invalid tab-local state is equivalent to an expired session.
  }
  storage.removeItem(sessionStorageKey)
  return undefined
}

// A random id for this login, kept beside the credentials and gone when they are.
export function loadLoginID(storage: Storage = sessionStorage): string | undefined {
  try {
    const stored = JSON.parse(storage.getItem(sessionStorageKey) ?? 'null') as { login?: unknown }
    return typeof stored?.login === 'string' ? stored.login : undefined
  } catch {
    return undefined
  }
}

export function clearSessionCredentials(storage: Storage = sessionStorage): void {
  storage.removeItem(sessionStorageKey)
  for (let index = storage.length - 1; index >= 0; index--) {
    const key = storage.key(index)
    if (key?.startsWith('kata.web.first-task.')) storage.removeItem(key)
  }
}

const newLoginID = () => crypto.getRandomValues(new Uint32Array(4)).join()

async function acceptSessionResponse(
  response: Response,
  storage: Storage,
  failureMessage: string,
): Promise<AuthenticatedSession> {
  if (!response.ok) {
    throw new Error(failureMessage)
  }
  const body = (await response.json()) as Partial<SessionResponse>
  if (
    typeof body.session !== 'string' ||
    !body.session ||
    typeof body.csrf !== 'string' ||
    !body.csrf ||
    typeof body.return_path !== 'string' ||
    typeof body.writable !== 'boolean' ||
    (body.updates !== 'sse' && body.updates !== 'poll') ||
    typeof body.actor_policy !== 'string'
  ) {
    throw new Error(failureMessage)
  }
  assertValidIssueScopedCapabilities(body, failureMessage)
  const credentials = { session: body.session, csrf: body.csrf }
  storage.setItem(sessionStorageKey, JSON.stringify({ ...credentials, login: newLoginID() }))
  return {
    kind: 'authenticated',
    credentials,
    capabilities: {
      writable: body.writable,
      updates: body.updates,
      actorPolicy: body.actor_policy,
    },
    returnPath: normalizeReturnPath(body.return_path, applicationRoutePath()),
  }
}

function normalizeReturnPath(value: string | null, fallback: string): string {
  if (!value || !value.startsWith('/') || value.startsWith('//')) return fallback
  try {
    const parsed = new URL(value, 'https://daemon.example')
    if (parsed.origin !== 'https://daemon.example') return fallback
    return parsed.pathname + parsed.search
  } catch {
    return fallback
  }
}
