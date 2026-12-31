import { AuthenticationRequiredError } from '../auth/session'
import { responseTriggeredAuthenticationTransition } from '../api/client'
import { retryTransientRead } from '../api/retry'

export type WebDaemonHealth = 'connected' | 'auth_required' | 'down' | 'upgrade_required'

export interface WebDaemonInfo {
  id: string
  url: string
  default: boolean
  local?: boolean
  auth: 'none' | 'token'
  health: WebDaemonHealth
  hint?: string
}

export interface WebDaemonRoster {
  daemons: WebDaemonInfo[]
  // The gateway applies the link endpoint's active-daemon rules, so a local
  // fallback entry in the roster does not by itself permit linking.
  repositoryLinkingAllowed: boolean
}

const daemonHeader = 'X-Kata-Web-Daemon'
const daemonProxyPrefix = '/api/v1/ui/proxy'
export const rosterUnavailable = 'Check that Kata is running, then try again.'

export function createDaemonFetch(
  readDaemon: () => string | undefined,
  upstream: typeof fetch = fetch,
): typeof fetch {
  return async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    const daemonID = readDaemon()
    const rawURL =
      input instanceof Request ? input.url : new URL(String(input), window.location.origin).href
    if (!daemonID || !proxyablePath(rawURL)) return upstream(input, init)

    const request = requestFrom(input, init)
    const target = new URL(request.url)
    target.pathname = daemonProxyPrefix + target.pathname
    const headers = new Headers(request.headers)
    headers.set(daemonHeader, daemonID)
    const body =
      request.method === 'GET' || request.method === 'HEAD' || request.body === null
        ? undefined
        : await request.arrayBuffer()
    return upstream(target, {
      method: request.method,
      headers,
      ...(body === undefined ? {} : { body }),
      credentials: request.credentials,
      redirect: request.redirect,
      signal: request.signal,
    })
  }
}

export async function fetchWebDaemons(
  fetcher: typeof fetch,
  signal: AbortSignal,
  selected?: string,
): Promise<WebDaemonRoster> {
  const { response, body } = await retryTransientRead(
    () =>
      fetcher('/api/v1/ui/daemons', {
        method: 'GET',
        headers: selected ? { [daemonHeader]: selected } : {},
        credentials: 'same-origin',
        redirect: 'error',
        signal,
      }),
    signal,
    (response) => response.text(),
  )
  if (response.status === 401) {
    throw new AuthenticationRequiredError(
      rosterUnavailable,
      responseTriggeredAuthenticationTransition(response),
    )
  }
  if (!response.ok) throw new Error(rosterUnavailable)
  const value: unknown = JSON.parse(body as string)
  if (
    !isRecord(value) ||
    !Array.isArray(value.daemons) ||
    (value.repository_linking_allowed !== undefined &&
      typeof value.repository_linking_allowed !== 'boolean')
  ) {
    throw new Error(rosterUnavailable)
  }
  const daemons = value.daemons.map(parseDaemon)
  if (daemons.length === 0 || daemons.filter((daemon) => daemon.default).length !== 1) {
    throw new Error(rosterUnavailable)
  }
  return { daemons, repositoryLinkingAllowed: value.repository_linking_allowed === true }
}

function requestFrom(input: RequestInfo | URL, init?: RequestInit): Request {
  if (input instanceof Request) return new Request(input, init)
  return new Request(new URL(String(input), window.location.origin), init)
}

function proxyablePath(raw: string): boolean {
  const path = new URL(raw).pathname
  if (!path.startsWith('/api/v1/')) return false
  if (
    path === '/api/v1/ui/daemons' ||
    path === '/api/v1/ui/telemetry' ||
    path === '/api/v1/ui/promo' ||
    path === '/api/v1/ui/github-import' ||
    path.startsWith('/api/v1/ui/session')
  )
    return false
  if (path === '/api/v1/tokens' || path.startsWith('/api/v1/tokens/')) return false
  // Owner administration belongs to the source browser principal, just like
  // credential audit. The gateway never delegates it to a target credential.
  if (path === '/api/v1/teams' || path.startsWith('/api/v1/teams/')) return false
  if (/^\/api\/v1\/projects\/[^/]+\/access$/.test(path)) return false
  // Sync status belongs to the source project, including a selected local
  // catalog entry. The status view is withheld for remote workspaces.
  if (/^\/api\/v1\/projects\/[^/]+\/(federation|issue-sync\/github)\/status$/.test(path))
    return false
  return !path.startsWith(daemonProxyPrefix)
}

function parseDaemon(value: unknown): WebDaemonInfo {
  if (!isRecord(value)) throw new Error(rosterUnavailable)
  const { id, url, default: isDefault, auth, health, hint, local } = value
  if (
    typeof id !== 'string' ||
    id.length === 0 ||
    typeof url !== 'string' ||
    typeof isDefault !== 'boolean' ||
    (local !== undefined && typeof local !== 'boolean') ||
    (auth !== 'none' && auth !== 'token') ||
    (health !== 'connected' &&
      health !== 'auth_required' &&
      health !== 'down' &&
      health !== 'upgrade_required') ||
    (hint !== undefined && typeof hint !== 'string')
  ) {
    throw new Error(rosterUnavailable)
  }
  return {
    id,
    url,
    default: isDefault,
    local: local === true,
    auth,
    health,
    ...(typeof hint === 'string' && hint ? { hint } : {}),
  }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}
