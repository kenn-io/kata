const suffix = / \[(member:[0-9a-f-]{36}; enrollment|service-account:[0-9a-f-]{36}; token):[0-9a-f-]{36}\](?![\s\S])/
const graphemes = new Intl.Segmenter()

export function authorName(author: string): string {
  return author.replace(suffix, '')
}

export function authorInitial(author: string): string | undefined {
  return graphemes.segment(author).containing(0)?.segment.toUpperCase()
}
