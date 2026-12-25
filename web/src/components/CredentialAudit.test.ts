import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { setGeneratedFetch } from '../lib/api/client'
import type { MutationContext } from '../lib/mutations/controller'
import type { TokenOut } from '../lib/api/generated'
import CredentialAudit from './CredentialAudit.svelte'
import { requestJSON, requestURL } from '../test/fetch'

const tokens: TokenOut[] = [
  {
    id: 7,
    name: 'Build worker',
    actor: 'agent-a',
    state: 'live',
    access: 'write',
    created_at: '2026-09-14T10:00:00Z',
    expires_at: '2026-09-16T10:00:00Z',
    last_used_at: '2026-09-15T09:30:00Z',
    revoked_at: null,
    scope: {
      kind: 'issue_subtree',
      project_uid: '01J00000000000000000000002',
      root_issue_uid: '01J00000000000000000000001',
    },
  },
  {
    id: 8,
    name: null,
    actor: 'admin-user',
    state: 'expired',
    access: 'write',
    created_at: '2026-09-01T10:00:00Z',
    expires_at: '2026-09-10T10:00:00Z',
    last_used_at: null,
    revoked_at: null,
  },
  {
    id: 9,
    name: '<img src=x onerror=alert(1)>',
    actor: '<script>alert(1)</script>',
    state: 'revoked',
    access: 'write',
    created_at: '2026-08-01T10:00:00Z',
    last_used_at: '2026-08-02T10:00:00Z',
    revoked_at: '2026-08-03T10:00:00Z',
  },
]

describe('CredentialAudit', () => {
  afterEach(cleanup)

  it('creates and revokes a token', async () => {
    const calls: string[] = []
    setGeneratedFetch(async (input) => {
      calls.push(new URL(requestURL(input)).pathname)
      return Response.json({ plaintext: 'example-secret', token: tokens[0] })
    })
    const drafts: unknown[] = []
    const onMutation = async (
      draft: unknown,
      mutate: (context: MutationContext) => Promise<unknown>,
    ) => {
      drafts.push(draft)
      await mutate({ headers: new Headers(), body: (body) => body })
      return true
    }
    const onRefresh = vi.fn()
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(true)
    const onIssued = vi.fn()
    const onDismissIssued = vi.fn()
    const view = render(CredentialAudit, {
      props: auditProps({ onMutation, onRefresh, onIssued, onDismissIssued }),
    })
    await fireEvent.click(screen.getByRole('button', { name: 'New token' }))
    expect(document.activeElement).toBe(screen.getByLabelText('Account'))
    await fireEvent.input(screen.getByLabelText('Account'), { target: { value: 'example-bot' } })
    await fireEvent.input(screen.getByLabelText('Name'), { target: { value: 'Build' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Create' }))
    await waitFor(() => expect(onIssued).toHaveBeenCalledWith('example-secret'))
    await view.rerender({ issuedToken: 'example-secret' })
    expect(await screen.findByText('example-secret')).not.toBeNull()
    expect(screen.getByRole('button', { name: 'Copy token' })).not.toBeNull()
    await waitFor(() => expect(onRefresh).toHaveBeenCalledOnce())
    await waitFor(() =>
      expect(
        screen.getByRole<HTMLButtonElement>('button', { name: 'Revoke Build worker' }).disabled,
      ).toBe(false),
    )
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'New token' }).disabled).toBe(true)
    expect(drafts[0]).toEqual({ actor: 'example-bot', name: 'Build' })
    await view.rerender({ error: "Couldn't load credentials." })
    expect(screen.getByText('example-secret')).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Done' }))
    expect(onDismissIssued).toHaveBeenCalledOnce()
    await view.rerender({ issuedToken: undefined })
    expect(screen.queryByText('example-secret')).toBeNull()
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'New token' }).disabled).toBe(
      false,
    )
    await view.rerender({ error: undefined })
    await fireEvent.click(screen.getByRole('button', { name: 'Revoke Build worker' }))
    expect(confirm).toHaveBeenCalledWith('Revoke Build worker?')
    expect(calls).toEqual(['/api/v1/tokens', '/api/v1/tokens/7/actions/revoke'])
    await waitFor(() => expect(onRefresh).toHaveBeenCalledTimes(2))
    confirm.mockRestore()
  })

  it('explains the switch and sends nothing on Cancel', async () => {
    const postFetch = vi.fn<typeof fetch>()
    render(CredentialAudit, {
      props: auditProps({ onMutation: vi.fn(), postFetch, sharedToken: true }),
    })
    expect(screen.queryByRole('button', { name: 'New token' })).toBeNull()
    expect(screen.getByText('This server uses one shared token.')).not.toBeNull()
    expect(screen.getByRole('button', { name: 'Revoke Build worker' })).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Switch to per-person tokens' }))
    const panel = screen.getByRole('group', { name: 'Switch to per-person tokens' })
    expect(screen.queryByText('This server uses one shared token.')).toBeNull()
    expect(
      within(panel).getByText(
        "Agents, command lines, and this browser using the shared token can still read and manage tokens, but can't change tasks until they sign in with their own. Joined servers keep syncing, but joining a new one needs an account with its own token. Kata restarts.",
      ),
    ).not.toBeNull()
    expect(
      within(panel).getByText(
        'MCP clients stop working with their current credentials, shared or separate. Give each one its own token.',
      ),
    ).not.toBeNull()
    await fireEvent.click(within(panel).getByRole('button', { name: 'Cancel' }))
    expect(postFetch).not.toHaveBeenCalled()
    expect(screen.getByRole('button', { name: 'Switch to per-person tokens' })).not.toBeNull()
  })

  describe('switching to per-person tokens', () => {
    const restarting =
      "Restarting Kata with per-person tokens. Kata asks you to sign in when it's back."

    afterEach(() => vi.useRealTimers())

    async function confirmSwitch(reply: () => Promise<Response>) {
      vi.useFakeTimers()
      const requests: { method: string; path: string; body: unknown }[] = []
      const postFetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        requests.push({
          method: init?.method ?? 'GET',
          path: new URL(requestURL(input)).pathname,
          body: JSON.parse(init?.body as string),
        })
        return reply()
      })
      const view = render(CredentialAudit, {
        props: auditProps({ onMutation: vi.fn(), postFetch, sharedToken: true }),
      })
      await fireEvent.click(screen.getByRole('button', { name: 'Switch to per-person tokens' }))
      await fireEvent.click(screen.getByRole('button', { name: 'Switch and restart' }))
      return { view, requests }
    }

    it('keeps the restart status while the page reconnects', async () => {
      const { view, requests } = await confirmSwitch(async () => Response.json({}))
      expect(requests).toEqual([
        { method: 'PUT', path: '/api/v1/daemon/settings', body: { require_token_identity: true } },
      ])
      await vi.advanceTimersByTimeAsync(0)
      expect(screen.getByText(restarting)).not.toBeNull()
      expect(screen.queryByRole('button', { name: 'Switch to per-person tokens' })).toBeNull()
      // Editing pauses while the page is disconnected, which drops onMutation.
      await view.rerender({ onMutation: undefined })
      expect(screen.getByText(restarting)).not.toBeNull()
    })

    it('shows the reason when the server refuses, and lets the user try again', async () => {
      const reason = "This server can't restart itself, so nothing changed."
      // The daemon sends validation refusals as HTTP 400 with status 422 in the body.
      const { requests } = await confirmSwitch(async () =>
        Response.json(
          { status: 422, error: { code: 'validation', message: reason } },
          { status: 400 },
        ),
      )
      await vi.advanceTimersByTimeAsync(0)
      expect(screen.getByRole('alert').textContent).toContain(reason)
      expect(screen.queryByText(restarting)).toBeNull()
      expect(
        screen.getByRole<HTMLButtonElement>('button', { name: 'Switch to per-person tokens' })
          .disabled,
      ).toBe(false)
      await vi.advanceTimersByTimeAsync(120_000)
      expect(screen.getByRole('alert').textContent).toContain(reason)
      await fireEvent.click(screen.getByRole('button', { name: 'Switch to per-person tokens' }))
      await fireEvent.click(screen.getByRole('button', { name: 'Switch and restart' }))
      expect(requests).toHaveLength(2)
    })

    it('keeps the reason for a refusal under Details', async () => {
      const message = "Couldn't switch to per-person tokens. Nothing changed."
      const details = 'storage is read-only; inspect /srv/kata/daemon.log'
      await confirmSwitch(async () =>
        Response.json(
          { status: 422, error: { code: 'validation', message, data: { details } } },
          { status: 400 },
        ),
      )
      await vi.advanceTimersByTimeAsync(0)
      expect(screen.getByRole('alert').textContent).toContain(message)
      expect(screen.getByRole('alert').textContent).not.toContain(details)
      const disclosure = screen.getByText('Details').closest('details')
      expect(disclosure?.open).toBe(false)
      expect(disclosure?.textContent).toContain(details)
    })

    it('says the switch may already be saved when Kata does not come back in two minutes', async () => {
      await confirmSwitch(async () => {
        throw new TypeError('Failed to fetch')
      })
      await vi.advanceTimersByTimeAsync(120_000)
      expect(screen.getByRole('alert').textContent).toContain(
        "Kata hasn't come back after two minutes. The switch may already be saved. Once the server is back, reload this page to check whether it took effect.",
      )
      expect(screen.queryByRole('button', { name: 'Switch to per-person tokens' })).toBeNull()
    })

    it('leaves the restart status as the only report while Kata is away', async () => {
      const { view } = await confirmSwitch(async () => {
        throw new TypeError('Failed to fetch')
      })
      await view.rerender({ error: "Couldn't load credentials." })
      expect(screen.getByText(restarting)).not.toBeNull()
      expect(screen.queryByText("Couldn't load credentials.")).toBeNull()
      await vi.advanceTimersByTimeAsync(120_000)
      expect(screen.getAllByRole('alert')).toHaveLength(1)
      expect(screen.queryByText("Couldn't load credentials.")).toBeNull()
    })

    it('reports a failed refresh after the switch times out', async () => {
      const { view } = await confirmSwitch(async () => {
        throw new TypeError('Failed to fetch')
      })
      await vi.advanceTimersByTimeAsync(120_000)
      await fireEvent.click(screen.getByRole('button', { name: 'Refresh credentials' }))
      await view.rerender({ error: "Couldn't load credentials." })
      expect(screen.getByRole('alert').textContent).toContain("Couldn't load credentials.")
    })
  })

  it('asks a shared-token sign-in after the switch to create its own token', async () => {
    const hint =
      'Create your own token, then open Kata in a new tab and sign in with it to change tasks.'
    const view = render(CredentialAudit, {
      props: auditProps({ onMutation: vi.fn(), bootstrap: true }),
    })
    expect(screen.getByText(hint)).not.toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'New token' }))
    expect(screen.getByText(hint)).not.toBeNull()
    await view.rerender({ issuedToken: 'example-secret' })
    expect(screen.queryByText(hint)).toBeNull()
    expect(
      screen.getByText('Then open Kata in a new tab and sign in with it to change tasks.'),
    ).not.toBeNull()
  })

  it('reads each credential as one compact row', () => {
    render(CredentialAudit, { props: auditProps() })

    expect(screen.getByRole('heading', { name: 'Tokens' })).not.toBeNull()
    expect(screen.queryByRole('table')).toBeNull()
    const rows = within(screen.getByRole('list', { name: 'Credentials' })).getAllByRole('listitem')
    expect(rows).toHaveLength(3)

    const scoped = rows[0]!.textContent ?? ''
    expect(scoped).toContain('Build worker')
    expect(scoped).toContain('agent-a')
    expect(scoped).toContain('Created')
    expect(scoped).toContain('Last used')
    expect(scoped).toContain('Expires')
    expect(scoped).toContain('Scoped to issue subtree')
    expect(scoped).toContain('01J00000000000000000000002')
    expect(scoped).toContain('01J00000000000000000000001')
    expect(scoped).not.toContain('Revoked')

    expect(rows[1]!.textContent).toContain('Expired')
    expect(rows[1]!.textContent).not.toContain('Last used')
    expect(rows[1]!.textContent).toContain('Never used')
    expect(rows[2]!.textContent).toContain('Revoked')
    expect(screen.getByText('<script>alert(1)</script>')).not.toBeNull()
    expect(scoped).toContain('ID 7')
    expect(rows[1]!.textContent).toContain('ID 8')
    expect(screen.queryByRole('button', { name: /revoke/i })).toBeNull()
  })

  it('creates a read-only token when Read-only is checked', async () => {
    const bodies: unknown[] = []
    setGeneratedFetch(async (_input, init) => {
      bodies.push(requestJSON(init?.body))
      return Response.json({ plaintext: 'example-secret', token: tokens[0] })
    })
    const onMutation = async (
      _draft: unknown,
      mutate: (context: MutationContext) => Promise<unknown>,
    ) => {
      await mutate({ headers: new Headers(), body: (body) => body })
      return true
    }
    render(CredentialAudit, { props: auditProps({ onMutation }) })
    await fireEvent.click(screen.getByRole('button', { name: 'New token' }))
    await fireEvent.input(screen.getByLabelText('Account'), { target: { value: 'example-bot' } })
    await fireEvent.input(screen.getByLabelText('Name'), { target: { value: 'Build' } })
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Read-only' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Create' }))
    await waitFor(() => expect(bodies).toHaveLength(1))
    expect(bodies[0]).toEqual({ actor: 'example-bot', name: 'Build', access: 'read' })
  })

  it('marks a read-only credential', () => {
    render(CredentialAudit, {
      props: auditProps({ tokens: [{ ...tokens[0]!, access: 'read' }, tokens[1]!] }),
    })
    const rows = within(screen.getByRole('list', { name: 'Credentials' })).getAllByRole('listitem')
    expect(rows[0]!.textContent).toContain('Read-only')
    expect(rows[1]!.textContent).not.toContain('Read-only')
  })

  it('shows both expiry and revocation dates for a revoked credential', () => {
    const revoked = { ...tokens[2]!, expires_at: '2026-09-10T10:00:00Z' }
    render(CredentialAudit, { props: auditProps({ tokens: [revoked] }) })

    const row = screen.getByRole('listitem')
    expect(row.querySelector('time[datetime="2026-09-10T10:00:00Z"]')).not.toBeNull()
    expect(row.querySelector('time[datetime="2026-08-03T10:00:00Z"]')).not.toBeNull()
  })

  it('shows the local expiry date matching the tooltip', () => {
    const originalTimezone = process.env.TZ
    process.env.TZ = 'America/New_York'
    try {
      const expires = '2026-12-01T00:30:00Z'
      render(CredentialAudit, {
        props: auditProps({ tokens: [{ ...tokens[0]!, expires_at: expires }] }),
      })
      const time = document.querySelector(`time[datetime="${expires}"]`)!
      expect(time.textContent).toMatch(/^Nov 30(?:, 2026)?$/)
      expect(time.getAttribute('title')).toContain('Nov 30, 2026')
    } finally {
      if (originalTimezone === undefined) delete process.env.TZ
      else process.env.TZ = originalTimezone
    }
  })

  it('filters a short credential list and says when none match', async () => {
    const muller: TokenOut = { ...tokens[2]!, id: 10, name: 'Müller worker', actor: 'agent-b' }
    const hare: TokenOut = { ...muller, id: 11, name: 'Зайка worker', actor: 'agent-c' }
    render(CredentialAudit, { props: auditProps({ tokens: [...tokens, muller, hare] }) })

    expect(screen.getByRole('group', { name: 'Credential filters' })).not.toBeNull()
    await fireEvent.click(screen.getByRole('combobox', { name: 'Credential state: Any state' }))
    await fireEvent.click(screen.getByRole('option', { name: 'Live' }))
    expect(screen.getByText('Build worker')).not.toBeNull()
    expect(screen.queryByText('admin-user')).toBeNull()

    await fireEvent.click(screen.getByRole('combobox', { name: 'Credential scope: Any scope' }))
    await fireEvent.click(screen.getByRole('option', { name: 'All issues' }))
    expect(screen.getByText('No matching credentials')).not.toBeNull()

    await fireEvent.click(screen.getByRole('combobox', { name: 'Credential state: Live' }))
    await fireEvent.click(screen.getByRole('option', { name: 'Revoked' }))
    await fireEvent.input(screen.getByRole('searchbox', { name: 'Search credentials' }), {
      target: { value: 'SCRIPT>ALERT' },
    })
    expect(screen.getByText('<script>alert(1)</script>')).not.toBeNull()
    expect(screen.queryByText('Build worker')).toBeNull()

    await fireEvent.input(screen.getByRole('searchbox', { name: 'Search credentials' }), {
      target: { value: 'muller' },
    })
    expect(screen.getByText('Müller worker')).not.toBeNull()
    expect(screen.queryByText('<script>alert(1)</script>')).toBeNull()
    await fireEvent.input(screen.getByRole('searchbox', { name: 'Search credentials' }), {
      target: { value: 'и' },
    })
    expect(screen.queryByText('Зайка worker')).toBeNull()
  })

  it('refreshes, and shows loading, empty, and error states', async () => {
    const onRefresh = vi.fn()
    const view = render(CredentialAudit, { props: auditProps({ onRefresh }) })

    await fireEvent.click(screen.getByRole('button', { name: 'Refresh credentials' }))
    expect(onRefresh).toHaveBeenCalledOnce()

    await view.rerender({ loading: true })
    expect(
      screen.getByRole<HTMLButtonElement>('button', { name: 'Refresh credentials' }).disabled,
    ).toBe(true)
    expect(screen.getByRole('status').textContent).toContain('Refreshing credentials')

    await view.rerender({ loading: true, tokens: [] })
    expect(screen.getByRole('status').textContent).toContain('Loading credentials')

    await view.rerender({ loading: false, tokens: [] })
    expect(screen.getByRole('status').textContent).toContain('No tokens yet.')

    await view.rerender({ error: "Couldn't load credentials." })
    const alert = screen.getByRole('alert')
    expect(alert.dataset.tone).toBe('error')
    expect(within(alert).getByText("Couldn't load credentials.")).not.toBeNull()
  })
})

function auditProps(overrides: Record<string, unknown> = {}) {
  return {
    tokens,
    loading: false,
    onRefresh: vi.fn(),
    ...overrides,
  }
}
