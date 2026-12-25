import {
  readUIReferences,
  resolveUIIssueReference,
  type ReadUIReferencesParams,
  type UIIssueReference,
} from '../api/generated'

/**
 * Searches close targets for a task in the project `projectUID`: a task the text
 * names comes first, then that project's matches, then the rest, each with open
 * tasks before closed ones.
 */
export async function searchTaskReferences(
  query: string,
  stale: () => boolean,
  projectUID: string,
): Promise<UIIssueReference[]> {
  const ref = query.trim()
  // The daemon cuts results by ID, so closed tasks would push open ones out of a
  // single search. Enter picks the first row, so open ones are listed first.
  const searches: ReadUIReferencesParams[] = [
    { q: ref, project_uid: projectUID },
    { q: ref },
  ].flatMap((scope) => (['open', 'closed'] as const).map((status) => ({ ...scope, status })))
  // A pasted ID names one task, which a text search can rank out of reach.
  if (ref) {
    const resolved = await resolveUIIssueReference({ ref, project: projectUID })
    if (stale()) return []
    if (resolved.status === 200) searches.unshift({ issue_uid: [resolved.data.issue.uid] })
    // Not found means the text isn't an ID.
    else if (resolved.status !== 404) throw new Error('task lookup failed')
  }
  const results = await Promise.all(
    searches.map((search) => readUIReferences({ ...search, limit: 200 })),
  )
  if (stale()) return []
  const tasks = results.flatMap((result, index) => {
    // The task the text names can be deleted between its lookup and this read.
    if ((result.status as number) === 404 && searches[index]!.issue_uid) return []
    if (result.status !== 200) throw new Error('task search failed')
    return result.data.issues ?? []
  })
  return [...new Map(tasks.map((task) => [task.uid, task])).values()]
}
