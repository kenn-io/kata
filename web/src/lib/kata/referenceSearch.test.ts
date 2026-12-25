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
})
