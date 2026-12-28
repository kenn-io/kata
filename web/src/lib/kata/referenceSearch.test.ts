import { describe, expect, it, vi } from 'vitest'

import { readUIReferences, resolveUIIssueReference } from '../api/generated'
import { searchTaskReferences } from './referenceSearch'

vi.mock('../api/generated', () => ({
  readUIReferences: vi.fn(),
  resolveUIIssueReference: vi.fn(),
}))

describe('searchTaskReferences', () => {
  it('stops searching when it goes stale during the ID lookup', async () => {
    let stale = false
    vi.mocked(resolveUIIssueReference).mockImplementation(async () => {
      stale = true
      return { status: 404 } as Awaited<ReturnType<typeof resolveUIIssueReference>>
    })

    await expect(searchTaskReferences('abc123', () => stale, 'project-a')).resolves.toEqual([])
    expect(readUIReferences).not.toHaveBeenCalled()
  })

  it('keeps the text matches when the named task is deleted during the search', async () => {
    vi.mocked(resolveUIIssueReference).mockResolvedValue({
      status: 200,
      data: { issue: { uid: 'deleted' } },
    } as Awaited<ReturnType<typeof resolveUIIssueReference>>)
    vi.mocked(readUIReferences).mockImplementation(
      async (params) =>
        (params?.issue_uid
          ? { status: 404 }
          : { status: 200, data: { issues: [{ uid: 'match' }] } }) as Awaited<
          ReturnType<typeof readUIReferences>
        >,
    )

    await expect(searchTaskReferences('abc123', () => false, 'project-a')).resolves.toEqual([
      { uid: 'match' },
    ])
  })
})
