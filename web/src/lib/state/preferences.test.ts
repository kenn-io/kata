import { beforeEach, describe, expect, it, vi } from 'vitest'

import { defaultPreferences, originStabilityWarning, preferenceSetting } from './preferences'

describe('origin-local preferences', () => {
  beforeEach(() => localStorage.clear())
  it('defaults to the beside-list layout and pixel sash size', () => {
    expect(preferenceSetting().value).toMatchObject({
      splitDirection: 'horizontal',
      splitSize: 480,
    })
  })

  it('uses the default split direction for a partial saved record', () => {
    localStorage.setItem('kata.preferences.v1', '{}')
    expect(preferenceSetting().value.splitDirection).toBe('horizontal')
  })

  it('persists only presentation preferences under the versioned key', () => {
    const preferences = {
      ...defaultPreferences,
      theme: 'dark' as const,
      columns: ['owner', 'priority'],
      splitDirection: 'vertical' as const,
      splitSize: 520,
      collapsedGroups: ['system'],
      session: 'must-not-persist',
    }
    preferenceSetting().set(preferences)

    const raw = localStorage.getItem('kata.preferences.v1')
    expect(raw).toContain('"theme":"dark"')
    expect(raw).not.toContain('session')
    expect(preferenceSetting().value).toMatchObject({
      theme: 'dark',
      columns: ['owner', 'priority'],
      splitDirection: 'vertical',
      splitSize: 520,
      collapsedGroups: ['system'],
    })
  })

  it('remembers compact board cards and collapsed board columns', () => {
    preferenceSetting().set({
      ...defaultPreferences,
      boardCompact: true,
      collapsedBoardColumns: ['done', 'attention', 'done'],
      collapsedBoardParents: ['p2', 'p1', 'p2'],
    })

    expect(preferenceSetting().value).toMatchObject({
      boardCompact: true,
      collapsedBoardColumns: ['attention', 'done'],
      collapsedBoardParents: ['p1', 'p2'],
    })
  })

  it('starts with comfortable cards, every board column open, and remote highlights on', () => {
    expect(preferenceSetting().value).toMatchObject({
      boardCompact: false,
      collapsedBoardColumns: [],
      collapsedBoardParents: [],
      boardHighlightRemote: true,
    })
  })

  it('remembers turning remote-change highlights off', () => {
    preferenceSetting().set({ ...defaultPreferences, boardHighlightRemote: false })

    expect(preferenceSetting().value.boardHighlightRemote).toBe(false)
  })

  it('ignores malformed board settings', () => {
    localStorage.setItem(
      'kata.preferences.v1',
      JSON.stringify({
        boardCompact: 'yes',
        collapsedBoardColumns: [1, 2],
        collapsedBoardParents: false,
      }),
    )

    expect(preferenceSetting().value).toMatchObject({
      boardCompact: false,
      collapsedBoardColumns: [],
      collapsedBoardParents: [],
    })
  })

  it('keeps the navigation sidebar width and collapsed state', () => {
    expect(preferenceSetting().value).toMatchObject({ sidebarWidth: 240, sidebarCollapsed: false })

    preferenceSetting().set({ ...defaultPreferences, sidebarWidth: 320, sidebarCollapsed: true })

    expect(preferenceSetting().value).toMatchObject({ sidebarWidth: 320, sidebarCollapsed: true })
  })

  it('falls back and stays usable when storage is blocked', () => {
    vi.stubGlobal('localStorage', {
      getItem: () => {
        throw new Error('blocked')
      },
      setItem: () => {
        throw new Error('blocked')
      },
    })
    try {
      expect(preferenceSetting().value).toEqual(defaultPreferences)
      expect(() => preferenceSetting().set(defaultPreferences)).not.toThrow()
    } finally {
      vi.unstubAllGlobals()
    }
  })

  it('reports degraded origins without copying preference state', () => {
    expect(originStabilityWarning(false)).toContain('temporary browser origin')
    expect(originStabilityWarning(true)).toBeUndefined()
  })
})
