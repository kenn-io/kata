export function reference(project: string, shortID: string, title: string, status = 'open') {
  return {
    uid: `uid-${shortID}`,
    qualified_id: `${project}#${shortID}`,
    short_id: shortID,
    project_uid: `uid-${project}`,
    project_name: project,
    title,
    status,
  }
}
