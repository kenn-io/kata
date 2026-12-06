import { cleanup, fireEvent, render, screen } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import AgentSetupPrompt from './AgentSetupPrompt.svelte'

describe('AgentSetupPrompt', () => {
  afterEach(() => {
    cleanup()
    vi.unstubAllGlobals()
    vi.useRealTimers()
  })

  it('copies the setup prompt and announces it', async () => {
    vi.useFakeTimers()
    const writeText = vi.fn().mockResolvedValue(undefined)
    vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText } })
    const view = render(AgentSetupPrompt)

    await fireEvent.click(screen.getByRole('button', { name: 'Copy prompt' }))
    await vi.advanceTimersByTimeAsync(0)

    expect(writeText).toHaveBeenCalledWith(
      'Help me get started with Kata. Read https://katatracker.com/llms.txt, run `kata init` ' +
        "in this Git repository, and set up my coding agents to load Kata's instructions in every session.",
    )
    expect(screen.getByRole('button', { name: 'Copied' })).not.toBeNull()
    expect(screen.getByRole('status').textContent).toBe('Prompt copied')
    await vi.advanceTimersByTimeAsync(1500)
    expect(screen.getByRole('button', { name: 'Copy prompt' })).not.toBeNull()
    expect(screen.getByRole('status').textContent).toBe('')

    await fireEvent.click(screen.getByRole('button', { name: 'Copy prompt' }))
    await vi.advanceTimersByTimeAsync(0)
    view.unmount()
    expect(vi.getTimerCount()).toBe(0)
  })

  it('reports a copy the browser refused', async () => {
    const writeText = vi.fn().mockRejectedValue(new Error('denied'))
    vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText } })
    render(AgentSetupPrompt)

    await fireEvent.click(screen.getByRole('button', { name: 'Copy prompt' }))

    expect(await screen.findByRole('button', { name: 'Copy failed' })).not.toBeNull()
    expect(screen.getByRole('status').textContent).toBe('Could not copy the prompt')
  })
})
