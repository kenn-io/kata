import {
  readUIReferences,
  resolveUIIssueReference,
  type ReadUIReferencesParams,
  type UIIssueReference,
} from '../api/generated'

/**
 * Searches close targets for a task in `project`: a task the text names comes
 * first, then that project's matches, then the rest.
 */
export async function searchTaskReferences(
  query: string,
  stale: () => boolean,
  project: string,
  catalog?: readonly { project: { name: string; uid: string } }[] | null,
): Promise<UIIssueReference[]> {
  const ref = query.trim()
  const searches: ReadUIReferencesParams[] = [{ q: ref }]
  const own = catalog?.find((entry) => entry.project.name === project)?.project.uid
  if (own) searches.unshift({ q: ref, project_uid: own })
  // A pasted ID names one task, which a text search can rank out of reach.
  if (ref) {
    const resolved = await resolveUIIssueReference({ ref, project })
    if (resolved.status === 200) searches.unshift({ issue_uid: [resolved.data.issue.uid] })
    // Not found means the text isn't an ID.
    else if (resolved.status !== 404) throw new Error('task lookup failed')
  }
  const results = await Promise.all(
    searches.map((search) => readUIReferences({ ...search, limit: 200 })),
  )
  if (stale()) return []
  const tasks = results.flatMap((result) => {
    if (result.status !== 200) throw new Error('task search failed')
    // Enter picks the first row, so each search lists open tasks before closed ones.
    return [...(result.data.issues ?? [])].sort(
      (a, b) => Number(a.status === 'closed') - Number(b.status === 'closed'),
    )
  })
  return [...new Map(tasks.map((task) => [task.uid, task])).values()]
}
