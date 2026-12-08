import { describe, expect, test, vi } from 'vitest'

import { initializeMarkdownActions } from '../../../../docs/javascripts/markdown-actions.js'

function renderCopyButton(href = '/docs/guide/web-ui.md') {
  document.body.innerHTML = `
    <div class="kata-page-actions">
      <button type="button" data-copy-markdown="${href}">Copy Markdown</button>
    </div>`
  const button = document.querySelector('[data-copy-markdown]')
  if (!(button instanceof HTMLButtonElement)) {
    throw new Error('copy button missing')
  }
  return button
}

class FakeClipboardItem {
  constructor(items) {
    this.items = items
  }
}

describe('initializeMarkdownActions', () => {
  test('starts clipboard.write synchronously during the click gesture with a ClipboardItem promise', async () => {
    const button = renderCopyButton('/docs/guide/web-ui.md')
    let resolveFetch
    const fetchImpl = vi.fn(
      () =>
        new Promise((resolve) => {
          resolveFetch = resolve
        }),
    )

    let gestureActive = false
    let writtenText = null
    const clipboard = {
      write: vi.fn(async (items) => {
        // Mirrors Safari/WebKit rejecting clipboard writes after an async hop.
        if (!gestureActive) {
          throw new DOMException('User gesture expired', 'NotAllowedError')
        }
        const blob = await items[0].items['text/plain']
        writtenText = await blob.text()
      }),
      writeText: vi.fn(async () => {
        throw new Error('should prefer clipboard.write when ClipboardItem exists')
      }),
    }

    let resetCallback
    const scheduleReset = vi.fn((callback) => {
      resetCallback = callback
      return 42
    })
    const cancelReset = vi.fn()

    initializeMarkdownActions(document, {
      fetchImpl,
      clipboard,
      ClipboardItemCtor: FakeClipboardItem,
      scheduleReset,
      cancelReset,
    })
    // Re-initializing the same DOM should not attach a duplicate listener.
    initializeMarkdownActions(document, {
      fetchImpl,
      clipboard,
      ClipboardItemCtor: FakeClipboardItem,
      scheduleReset,
      cancelReset,
    })

    gestureActive = true
    button.click()
    gestureActive = false

    // clipboard.write must already have been invoked before fetch settles.
    expect(clipboard.write).toHaveBeenCalledTimes(1)
    expect(button.disabled).toBe(true)

    resolveFetch({
      ok: true,
      status: 200,
      text: async () => '# Web UI\n\nBoard view.\n',
    })

    await vi.waitFor(() => {
      expect(button.textContent).toBe('Copied')
    })

    expect(fetchImpl).toHaveBeenCalledTimes(1)
    expect(fetchImpl).toHaveBeenCalledWith('/docs/guide/web-ui.md', {
      headers: { Accept: 'text/markdown, text/plain;q=0.9' },
    })
    expect(writtenText).toBe('# Web UI\n\nBoard view.\n')
    expect(clipboard.writeText).not.toHaveBeenCalled()
    expect(button.dataset.copyState).toBe('copied')
    expect(button.disabled).toBe(false)

    resetCallback?.()
    expect(button.textContent).toBe('Copy Markdown')
    expect(button.dataset.copyState).toBeUndefined()
  })

  test('falls back to clipboard.writeText when ClipboardItem is unavailable', async () => {
    const button = renderCopyButton('/docs/guide/web-ui.md')
    const fetchImpl = vi.fn(async () => ({
      ok: true,
      status: 200,
      text: async () => '# Web UI\n',
    }))
    const clipboard = {
      writeText: vi.fn(async () => {}),
    }

    initializeMarkdownActions(document, {
      fetchImpl,
      clipboard,
      ClipboardItemCtor: null,
      scheduleReset: vi.fn(() => 9),
      cancelReset: vi.fn(),
    })

    button.click()
    await vi.waitFor(() => {
      expect(button.textContent).toBe('Copied')
    })

    expect(clipboard.writeText).toHaveBeenCalledWith('# Web UI\n')
    expect(button.dataset.copyState).toBe('copied')
  })

  test('reports failure when the Markdown fetch returns a non-OK status with ClipboardItem', async () => {
    const button = renderCopyButton('/docs/missing.md')
    const fetchImpl = vi.fn(async () => ({
      ok: false,
      status: 404,
      text: async () => 'Not found',
    }))
    const clipboard = {
      write: vi.fn(async (items) => {
        await items[0].items['text/plain']
      }),
    }

    initializeMarkdownActions(document, {
      fetchImpl,
      clipboard,
      ClipboardItemCtor: FakeClipboardItem,
      scheduleReset: vi.fn(() => 7),
      cancelReset: vi.fn(),
    })

    button.click()
    await vi.waitFor(() => {
      expect(button.textContent).toBe('Copy failed')
    })

    expect(button.dataset.copyState).toBe('error')
    expect(button.disabled).toBe(false)
  })

  test('skips clipboard.writeText when the Markdown fetch fails in fallback mode', async () => {
    const button = renderCopyButton('/docs/missing.md')
    const fetchImpl = vi.fn(async () => ({
      ok: false,
      status: 404,
      text: async () => 'Not found',
    }))
    const clipboard = {
      writeText: vi.fn(async () => {}),
    }

    initializeMarkdownActions(document, {
      fetchImpl,
      clipboard,
      ClipboardItemCtor: null,
      scheduleReset: vi.fn(() => 8),
      cancelReset: vi.fn(),
    })

    button.click()
    await vi.waitFor(() => {
      expect(button.textContent).toBe('Copy failed')
    })

    expect(clipboard.writeText).not.toHaveBeenCalled()
    expect(button.dataset.copyState).toBe('error')
    expect(button.disabled).toBe(false)
  })
})
