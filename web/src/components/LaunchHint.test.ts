import { cleanup, fireEvent, render, screen } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import LaunchHint from './LaunchHint.svelte'

afterEach(() => cleanup())

describe('LaunchHint', () => {
  it('offers Check again when the server is not set up for browser sign-in', async () => {
    const onReload = vi.fn()
    render(LaunchHint, { props: { help: 'unavailable', onSignIn: vi.fn(), onReload } })
    expect(screen.queryByRole('button', { name: 'Sign in' })).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Check again' }))
    expect(onReload).toHaveBeenCalledOnce()
  })

  it.each(['retry', 'host'] as const)('offers Sign in, not Check again, for %s', (help) => {
    render(LaunchHint, { props: { help, onSignIn: vi.fn(), onReload: vi.fn() } })
    expect(screen.getByRole('button', { name: 'Sign in' })).not.toBeNull()
    expect(screen.queryByRole('button', { name: 'Check again' })).toBeNull()
  })
})
