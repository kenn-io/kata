import { afterEach, describe, expect, it, vi } from 'vitest'

import {
  KATA_OPTIONAL_TASK_COLUMNS,
  KATA_TASK_COLUMNS_STORAGE_KEY,
  KATA_TASK_COLUMN_WIDTHS_STORAGE_KEY,
  defaultKataTaskColumnVisibility,
  loadKataTaskColumnVisibility,
  loadKataTaskColumnWidths,
  persistKataTaskColumnVisibility,
  persistKataTaskColumnWidths,
  summarizeBlockedBy,
} from './columns'

describe('Kata task column visibility', () => {
  afterEach(() => {
    vi.restoreAllMocks()
    localStorage.clear()
  })

  it('shows Project and hides ID and Blocked by by default', () => {
    expect(defaultKataTaskColumnVisibility()).toEqual({
      id: false,
      project: true,
      updated: true,
      priority: true,
      due: true,
      owner: true,
      blockedBy: false,
      tags: true,
    })
  })

  it('restores known columns and ignores duplicate or unknown keys', () => {
    localStorage.setItem(
      KATA_TASK_COLUMNS_STORAGE_KEY,
      JSON.stringify(['id', 'project', 'future-column', 'updated', 'id']),
    )
    expect(loadKataTaskColumnVisibility()).toEqual({
      id: true,
      project: true,
      updated: true,
      priority: false,
      due: false,
      owner: false,
      blockedBy: false,
      tags: false,
    })
  })

  it.each(['not-json', JSON.stringify({ visible: ['updated'] }), JSON.stringify(['updated', 3])])(
    'falls back for malformed storage: %s',
    (raw) => {
      localStorage.setItem(KATA_TASK_COLUMNS_STORAGE_KEY, raw)
      expect(loadKataTaskColumnVisibility()).toEqual(defaultKataTaskColumnVisibility())
    },
  )

  it('enables Project for saved v1 columns without writing on load', () => {
    localStorage.setItem('kata:issue-columns/v1', JSON.stringify(['updated', 'owner']))
    expect(loadKataTaskColumnVisibility()).toMatchObject({
      id: false,
      updated: true,
      owner: true,
      project: true,
      due: false,
    })
    expect(localStorage.getItem(KATA_TASK_COLUMNS_STORAGE_KEY)).toBeNull()
  })

  it('falls back when storage reads throw', () => {
    vi.spyOn(localStorage, 'getItem').mockImplementation(() => {
      throw new Error('blocked')
    })
    expect(loadKataTaskColumnVisibility()).toEqual(defaultKataTaskColumnVisibility())
  })

  it('persists visible keys and tolerates write failures', () => {
    persistKataTaskColumnVisibility({
      id: true,
      project: false,
      updated: true,
      priority: false,
      due: true,
      owner: false,
      blockedBy: false,
      tags: false,
    })
    expect(JSON.parse(localStorage.getItem(KATA_TASK_COLUMNS_STORAGE_KEY)!)).toEqual([
      'id',
      'due',
      'updated',
    ])
    vi.spyOn(localStorage, 'setItem').mockImplementation(() => {
      throw new Error('quota')
    })
    expect(() => persistKataTaskColumnVisibility(defaultKataTaskColumnVisibility())).not.toThrow()
    expect(KATA_OPTIONAL_TASK_COLUMNS.map((column) => column.id)).toEqual([
      'id',
      'project',
      'due',
      'updated',
      'priority',
      'owner',
      'blockedBy',
      'tags',
    ])
  })

  it('loads and clamps known saved widths', () => {
    localStorage.setItem(
      KATA_TASK_COLUMN_WIDTHS_STORAGE_KEY,
      JSON.stringify({ id: 20, project: 500, due: 72, unknown: 90, owner: 'wide' }),
    )
    expect(loadKataTaskColumnWidths()).toEqual({ id: 48, project: 480, due: 72 })
  })

  it.each(['not-json', 'null', '[]'])('uses default widths for malformed storage: %s', (raw) => {
    localStorage.setItem(KATA_TASK_COLUMN_WIDTHS_STORAGE_KEY, raw)
    expect(loadKataTaskColumnWidths()).toEqual({})
  })

  it('persists column widths and tolerates storage failures', () => {
    persistKataTaskColumnWidths({ id: 72, project: 120, due: 64 })
    expect(JSON.parse(localStorage.getItem(KATA_TASK_COLUMN_WIDTHS_STORAGE_KEY)!)).toEqual({
      id: 72,
      project: 120,
      due: 64,
    })
    vi.spyOn(localStorage, 'setItem').mockImplementation(() => {
      throw new Error('quota')
    })
    expect(() => persistKataTaskColumnWidths({ due: 80 })).not.toThrow()
  })
})

describe('summarizeBlockedBy', () => {
  const peers = ['a1', 'b2', 'c3', 'd4', 'e5'].map((short_id) => ({
    uid: `uid-${short_id}`,
    short_id,
    qualified_id: `example-project#${short_id}`,
  }))
  const row = 'example-project#row'

  it('returns empty parts without blockers', () => {
    expect(summarizeBlockedBy(undefined, row)).toEqual({ ids: '', more: '', title: '' })
    expect(summarizeBlockedBy([], row)).toEqual({ ids: '', more: '', title: '' })
  })

  it('lists up to three ids without a remainder', () => {
    expect(summarizeBlockedBy(peers.slice(0, 3), row)).toEqual({
      ids: 'a1, b2, c3',
      more: '',
      title: 'example-project#a1, example-project#b2, example-project#c3',
    })
  })

  it('cuts after three ids, reports +N separately, and titles every blocker', () => {
    const summary = summarizeBlockedBy(peers, row)
    expect(summary.ids).toBe('a1, b2, c3')
    expect(summary.more).toBe('+2')
    expect(summary.title).toBe(peers.map((peer) => peer.qualified_id).join(', '))
  })

  it('qualifies only blockers from another project', () => {
    const mixed = [peers[0]!, { uid: 'uid-z9', short_id: 'z9', qualified_id: 'other-project#z9' }]
    expect(summarizeBlockedBy(mixed, row).ids).toBe('a1, other-project#z9')
  })
})
