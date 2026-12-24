import {
  readUIReferences,
  resolveUIIssueReference,
  type ReadUIReferencesParams,
  type UIIssueReference,
} from '../api/generated'

/**
 * Searches tasks by typed text. The close form passes the closing task's project:
 * a task the text names comes first, then that project's matches, then the rest.
 */
export async function searchTaskReferences(
  query: string,
  stale: () => boolean,
  project?: string,
  catalog?: readonly { project: { name: string; uid: string } }[] | null,
): Promise<UIIssueReference[]> {
  const ref = query.trim()
  const searches: ReadUIReferencesParams[] = [{ q: ref }]
  if (project) {
    const own = catalog?.find((entry) => entry.project.name === project)?.project.uid
    if (own) searches.unshift({ q: ref, project_uid: own })
    // A pasted ID names one task, which a text search can rank out of reach.
    if (ref) {
      const resolved = await resolveUIIssueReference({ ref, project })
      if (stale()) return []
      if (resolved.status === 200) searches.unshift({ issue_uid: [resolved.data.issue.uid] })
      // Not found means the text isn't an ID. An older daemon answers 422.
      else if (resolved.status !== 404 && resolved.status !== 422) {
        throw new Error('task lookup failed')
      }
    }
  }
  const limit = project ? 200 : 20
  const results = await Promise.all(
    searches.map((search) => readUIReferences({ ...search, limit })),
  )
  if (stale()) return []
  const tasks = results.flatMap((result) => {
    if (result.status !== 200) throw new Error('task search failed')
    return result.data.issues ?? []
  })
  return [...new Map(tasks.map((task) => [task.uid, task])).values()]
}
