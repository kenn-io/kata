import { flushSync, mount, unmount } from 'svelte'
import { afterEach, expect, it, vi } from 'vitest'

import PromoNotice from './PromoNotice.svelte'

let component: ReturnType<typeof mount> | undefined

async function render(respond: () => Promise<Response>) {
  const fetch = vi.fn(respond)
  const onReport = vi.fn()
  component = mount(PromoNotice, { target: document.body, props: { fetch, onReport } })
  await vi.waitFor(() => expect(fetch).toHaveBeenCalledOnce())
  // Let the component settle on the response before asserting that it is empty.
  await new Promise((resolve) => setTimeout(resolve, 0))
  flushSync()
  return onReport
}

const claimed = async () =>
  Response.json({ text: 'Join the beta:', url: 'https://example.com/?utm_source=app#beta' })

afterEach(async () => {
  if (component) await unmount(component)
  component = undefined
})

it('shows the claimed notice until it is dismissed', async () => {
  const onReport = await render(claimed)
  expect(document.body.textContent).toContain('Join the beta:')
  expect(document.querySelector('a')?.href).toBe('https://example.com/?utm_source=app#beta')
  expect(document.querySelector('a')?.textContent.trim()).toBe('https://example.com/#beta')
  expect(onReport.mock.calls).toEqual([['beta_notice_shown']])

  document.querySelector('button')!.click()
  flushSync()
  expect(document.querySelector('.promo-notice')).toBeNull()
})

it.each([
  ['a click', new MouseEvent('click', { bubbles: true }), 1],
  ['a middle click', new MouseEvent('auxclick', { button: 1 }), 1],
  ['a right click', new MouseEvent('auxclick', { button: 2 }), 0],
])('counts %s correctly', async (_name, event, clicks) => {
  const onReport = await render(claimed)
  document.querySelector('a')!.dispatchEvent(event)
  expect(onReport.mock.calls.filter(([name]) => name === 'beta_notice_clicked')).toHaveLength(
    clicks,
  )
})

it.each([
  ['it was already seen', async () => new Response(null, { status: 204 })],
  ['the request fails', () => Promise.reject(new TypeError('offline'))],
])('shows nothing when %s', async (_name, respond) => {
  const onReport = await render(respond)
  expect(document.querySelector('.promo-notice')).toBeNull()
  expect(onReport).not.toHaveBeenCalled()
})

it('waits for a background tab to become visible', async () => {
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  const fetch = vi.fn(claimed)
  component = mount(PromoNotice, { target: document.body, props: { fetch, onReport: vi.fn() } })
  flushSync()
  expect(fetch).not.toHaveBeenCalled()

  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  document.dispatchEvent(new Event('visibilitychange'))
  await vi.waitFor(() => expect(document.querySelector('a')).not.toBeNull())
  expect(fetch).toHaveBeenCalledOnce()
  visibility.mockRestore()
})
