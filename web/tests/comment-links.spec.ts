import { expect, test } from './fixtures'

test('default detail composes typed replies and follows a backlink to its comment', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  async function comment(
    issue: string,
    body: string,
    replyTo?: string,
    kind = 'reply',
    actor = 'worker',
  ) {
    const response = await kata.request(
      page,
      credentials,
      'POST',
      `/api/v1/projects/${kata.projectID}/issues/${issue}/comments`,
      { actor, body, ...(replyTo ? { reply_to: replyTo, kind } : {}) },
    )
    expect(response.ok()).toBe(true)
    return ((await response.json()) as { comment: { uid: string } }).comment
  }
  const rootIssue = await kata.seedIssue(page, credentials, {
    title: 'Comment link finding',
    actor: 'worker',
  })
  const target = await comment(rootIssue.uid, 'Finding evidence')
  const replyIssue = await kata.seedIssue(page, credentials, {
    title: 'Comment link response',
    actor: 'worker',
  })
  const inbound = await comment(replyIssue.uid, 'Cross-issue response', target.uid)
  await comment(
    replyIssue.uid,
    'I reproduced the finding using the documented steps and observed the same result.',
    target.uid,
    'confirm',
    'verifier',
  )
  await comment(
    replyIssue.uid,
    'I followed the same steps with the current build and could not reproduce this result.',
    target.uid,
    'refute',
    'investigator',
  )
  await comment(replyIssue.uid, 'Replacement evidence remains available.', target.uid, 'supersede')
  await page.goto(`${kata.origin}/kata?issue=${rootIssue.uid}`)
  const detail = page.getByRole('region', { name: 'Task detail', exact: true })
  const commentAt = (uid: string) => detail.locator(`[data-comment-uid="${uid}"]`)
  const root = commentAt(target.uid)
  await expect(root).toContainText('Finding evidence')
  await root.hover()
  await root.getByRole('button', { name: 'Reply', exact: true }).click()
  await root.getByRole('radio', { name: 'Confirm, with evidence' }).click()
  const evidence = page.getByRole('textbox', { name: 'Reply evidence' })
  await evidence.fill('é'.repeat(39))
  await expect(page.getByRole('button', { name: 'Add comment', exact: true })).toBeDisabled()
  await evidence.fill('é'.repeat(40))
  const created = page.waitForResponse(
    (r) => r.request().method() === 'POST' && new URL(r.url()).pathname.endsWith('/comments'),
  )
  await page.getByRole('button', { name: 'Add comment', exact: true }).click()
  const response = await created
  expect(response.ok()).toBe(true)
  expect(response.request().postDataJSON()).toMatchObject({ reply_to: target.uid, kind: 'confirm' })
  await expect(detail.getByText('é'.repeat(40), { exact: true })).toBeVisible()
  await expect(root.getByRole('button', { name: 'Show 2 confirmation replies' })).toBeVisible()
  await expect(root.getByRole('button', { name: 'Show 1 refutation reply' })).toBeVisible()
  await expect(root.getByRole('button', { name: 'Show 1 superseding reply' })).toBeVisible()
  await root.getByRole('button', { name: 'Show 1 refutation reply' }).focus()
  await page.keyboard.press('Enter')
  await expect(root.getByRole('region', { name: 'Refutation replies', exact: true })).toContainText(
    'could not reproduce this result',
  )
  await root.getByRole('button', { name: 'Show 1 reply' }).click()
  await expect(root.getByRole('region', { name: 'Replies', exact: true })).toContainText(
    'Cross-issue response',
  )
  await root.getByRole('button', { name: new RegExp(`Open ${replyIssue.short_id}:`) }).click()
  await expect(commentAt(inbound.uid)).toBeFocused()
  await expect(commentAt(inbound.uid)).toContainText('Cross-issue response')
  await expect(commentAt(inbound.uid)).toContainText('Replies to')
  await page.getByRole('button', { name: 'Return to original comment' }).click()
  await expect(commentAt(target.uid)).toBeFocused()
  await page.setViewportSize({ width: 390, height: 844 })
  await expect(root.getByRole('button', { name: 'Show 2 confirmation replies' })).toBeVisible()
  await root.getByRole('button', { name: 'Show 2 confirmation replies' }).click()
  await page.screenshot({ path: '/tmp/comment-b-relations-browser.png', fullPage: true })
})
