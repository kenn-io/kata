// Typed readers for requests that tests capture from fetch mocks.

export function requestURL(input: RequestInfo | URL): string {
  return input instanceof Request ? input.url : String(input)
}

export function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

export function requestJSON(body: BodyInit | null | undefined): unknown {
  if (typeof body !== 'string') throw new Error('Expected a JSON string request body')
  return JSON.parse(body)
}

export async function jsonRecord(message: Body): Promise<Record<string, unknown>> {
  const value: unknown = await message.json()
  if (!isRecord(value)) throw new Error('Expected a JSON object body')
  return value
}
