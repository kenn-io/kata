const RESET_DELAY_MS = 2000

const initializedButtons = new WeakSet()

async function fetchMarkdown(sourceUrl, fetchImpl) {
  const response = await fetchImpl(sourceUrl, {
    headers: { Accept: 'text/markdown, text/plain;q=0.9' },
  })
  if (!response.ok) throw new Error(`HTTP ${response.status}`)
  return response.text()
}

function writeMarkdownToClipboard(
  markdownPromise,
  clipboard,
  ClipboardItemCtor,
) {
  if (!clipboard) {
    return Promise.reject(new Error('Clipboard API unavailable'))
  }
  if (
    typeof clipboard.write === 'function' &&
    typeof ClipboardItemCtor === 'function'
  ) {
    const blobPromise = markdownPromise.then(
      (text) => new Blob([text], { type: 'text/plain' }),
    )
    // Prevent an unhandled rejection if clipboard.write settles without observing blobPromise.
    blobPromise.catch(() => {})
    try {
      return clipboard.write([
        new ClipboardItemCtor({ 'text/plain': blobPromise }),
      ])
    } catch {
      // Fall back to writeText when ClipboardItem rejects Promise-valued items.
    }
  }
  if (typeof clipboard.writeText === 'function') {
    return markdownPromise.then((text) => clipboard.writeText(text))
  }
  return Promise.reject(new Error('Clipboard write unavailable'))
}

export function initializeMarkdownActions(
  root,
  {
    fetchImpl = globalThis.fetch?.bind(globalThis),
    clipboard = globalThis.navigator?.clipboard,
    ClipboardItemCtor = globalThis.ClipboardItem,
    scheduleReset = (callback) => setTimeout(callback, RESET_DELAY_MS),
    cancelReset = (id) => clearTimeout(id),
  } = {},
) {
  for (const button of root.querySelectorAll('[data-copy-markdown]')) {
    if (initializedButtons.has(button)) continue
    initializedButtons.add(button)

    const defaultLabel = button.textContent?.trim() || 'Copy Markdown'
    let resetTimer

    button.addEventListener('click', async () => {
      const sourceUrl = button.dataset.copyMarkdown
      if (!sourceUrl || typeof fetchImpl !== 'function') return

      // Start the fetch and clipboard write synchronously inside the click
      // handler so Safari/WebKit keeps user activation across the network hop.
      const markdownPromise = fetchMarkdown(sourceUrl, fetchImpl)
      markdownPromise.catch(() => {})
      if (resetTimer !== undefined) cancelReset(resetTimer)
      try {
        const writePromise = writeMarkdownToClipboard(
          markdownPromise,
          clipboard,
          ClipboardItemCtor,
        )
        button.disabled = true
        await Promise.all([markdownPromise, writePromise])
        button.textContent = 'Copied'
        button.dataset.copyState = 'copied'
      } catch {
        button.textContent = 'Copy failed'
        button.dataset.copyState = 'error'
      } finally {
        button.disabled = false
        resetTimer = scheduleReset(() => {
          button.textContent = defaultLabel
          delete button.dataset.copyState
        })
      }
    })
  }
}

function initializeCurrentPage() {
  initializeMarkdownActions(document)
}

if (document.readyState === 'loading') {
  document.addEventListener('DOMContentLoaded', initializeCurrentPage, {
    once: true,
  })
} else {
  initializeCurrentPage()
}

globalThis.document$?.subscribe(initializeCurrentPage)
