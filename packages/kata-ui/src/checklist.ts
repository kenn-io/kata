import type { KataChecklistItem } from './types.js'

/**
 * Reads checklist metadata that another Kata server may have stored unchecked.
 * Malformed items are left out. A repeated ID gets a suffix, so each row can be
 * shown and edited on its own.
 */
export function checklistItems(value: unknown): KataChecklistItem[] {
  if (!Array.isArray(value)) return []
  const seen = new Set<string>()
  return value.flatMap((raw: unknown) => {
    const item = raw as Partial<KataChecklistItem> | null
    if (typeof item?.id !== 'string' || typeof item.text !== 'string') return []
    let id = item.id
    for (let copy = 2; seen.has(id); copy++) id = `${item.id}-${copy}`
    seen.add(id)
    return [{ ...item, id, text: item.text, done: item.done === true }]
  })
}
