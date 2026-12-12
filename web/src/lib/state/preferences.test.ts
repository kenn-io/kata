import { beforeEach, describe, expect, it, vi } from 'vitest'

import {
  defaultPreferences,
  loadPreferences,
  originStabilityWarning,
  savePreferences,
} from './preferences'

describe('origin-local preferences', () => {
  beforeEach(() => localStorage.clear())
  it('defaults to the beside-list layout and pixel sash size', () => {
    expect(loadPreferences()).toMatchObject({
      splitDirection: 'horizontal',
      splitSize: 480,
    })
  })

  it('uses the default split direction for a partial saved record', () => {
    const storage = localStorage
    storage.setItem('kata.preferences.v1', '{}')
    expect(loadPreferences().splitDirection).toBe('horizontal')
  })

  it('persists only presentation preferences under the versioned key', () => {
    const storage = localStorage
    savePreferences({
      ...defaultPreferences,
      theme: 'dark',
      columns: ['owner', 'priority'],
      splitDirection: 'vertical',
      splitSize: 520,
      collapsedGroups: ['system'],
      session: 'must-not-persist',
    })

    const raw = storage.getItem('kata.preferences.v1')
    expect(raw).toContain('"theme":"dark"')
    expect(raw).not.toContain('session')
    expect(loadPreferences()).toMatchObject({
      theme: 'dark',
      columns: ['owner', 'priority'],
      splitDirection: 'vertical',
      splitSize: 520,
      collapsedGroups: ['system'],
    })
  })

  it('remembers compact board cards and collapsed board columns', () => {
    savePreferences({
      ...defaultPreferences,
      boardCompact: true,
      collapsedBoardColumns: ['done', 'attention', 'done'],
    })

    expect(loadPreferences()).toMatchObject({
      boardCompact: true,
      collapsedBoardColumns: ['attention', 'done'],
    })
  })

  it('starts with comfortable cards, every board column open, and remote highlights on', () => {
    expect(loadPreferences()).toMatchObject({
      boardCompact: false,
      collapsedBoardColumns: [],
      boardHighlightRemote: true,
    })
  })

  it('remembers turning remote-change highlights off', () => {
    savePreferences({ ...defaultPreferences, boardHighlightRemote: false })

    expect(loadPreferences().boardHighlightRemote).toBe(false)
  })

  it('ignores malformed board settings', () => {
    const storage = localStorage
    storage.setItem(
      'kata.preferences.v1',
      JSON.stringify({ boardCompact: 'yes', collapsedBoardColumns: [1, 2] }),
    )

    expect(loadPreferences()).toMatchObject({
      boardCompact: false,
      collapsedBoardColumns: [],
    })
  })

  it('keeps the navigation sidebar width and collapsed state', () => {
    expect(loadPreferences()).toMatchObject({ sidebarWidth: 240, sidebarCollapsed: false })

    savePreferences({ ...defaultPreferences, sidebarWidth: 320, sidebarCollapsed: true })

    expect(loadPreferences()).toMatchObject({ sidebarWidth: 320, sidebarCollapsed: true })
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
      expect(loadPreferences()).toEqual(defaultPreferences)
      expect(() => savePreferences(defaultPreferences)).not.toThrow()
    } finally {
      vi.unstubAllGlobals()
    }
  })

  it('reports degraded origins without copying preference state', () => {
    expect(originStabilityWarning(false)).toContain('temporary browser origin')
    expect(originStabilityWarning(true)).toBeUndefined()
  })
})
