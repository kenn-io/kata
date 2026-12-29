import { Setting } from '@kenn-io/kit-ui'

export const preferencesStorageKey = 'kata.preferences.v1'

export interface Preferences {
  theme: 'system' | 'light' | 'dark'
  columns: string[]
  splitDirection: 'horizontal' | 'vertical'
  splitSize: number
  collapsedGroups: string[]
  /** Board cards show one line each. */
  boardCompact: boolean
  /** Board column IDs (such as `done`) shown as narrow strips. */
  collapsedBoardColumns: string[]
  /** Parent UIDs whose subtasks are hidden on the board. */
  collapsedBoardParents: string[]
  /** Flash board cards that someone else moved or added. */
  boardHighlightRemote: boolean
  sidebarWidth: number
  sidebarCollapsed: boolean
}

export const minSidebarWidth = 180
export const maxSidebarWidth = 600

export const defaultPreferences: Preferences = {
  theme: 'system',
  columns: ['status', 'title'],
  splitDirection: 'horizontal',
  splitSize: 480,
  collapsedGroups: [],
  boardCompact: false,
  collapsedBoardColumns: [],
  collapsedBoardParents: [],
  boardHighlightRemote: true,
  sidebarWidth: 240,
  sidebarCollapsed: false,
}

function preferenceSetting(): Setting<Preferences> {
  return new Setting(preferencesStorageKey, cloneDefaults(), {
    parse(raw) {
      try {
        const value = JSON.parse(raw) as Partial<Preferences>
        if (!value || typeof value !== 'object' || Array.isArray(value)) return undefined
        return {
          theme: value.theme === 'light' || value.theme === 'dark' ? value.theme : 'system',
          columns: stringArray(value.columns, defaultPreferences.columns),
          splitDirection: value.splitDirection === 'vertical' ? 'vertical' : 'horizontal',
          splitSize:
            typeof value.splitSize === 'number' && value.splitSize >= 160 && value.splitSize <= 4000
              ? value.splitSize
              : defaultPreferences.splitSize,
          collapsedGroups: stringArray(value.collapsedGroups, []),
          boardCompact: value.boardCompact === true,
          collapsedBoardColumns: stringArray(value.collapsedBoardColumns, []),
          collapsedBoardParents: stringArray(value.collapsedBoardParents, []),
          boardHighlightRemote: value.boardHighlightRemote !== false,
          sidebarWidth: sidebarWidth(value.sidebarWidth),
          sidebarCollapsed: value.sidebarCollapsed === true,
        }
      } catch {
        return undefined
      }
    },
    format: JSON.stringify,
  })
}

export function loadPreferences(): Preferences {
  return preferenceSetting().value
}

export function savePreferences(value: Preferences): void
export function savePreferences(value: Partial<Preferences> & Record<string, unknown>): void
export function savePreferences(value: Partial<Preferences>): void {
  const current = { ...cloneDefaults(), ...value }
  const allowed: Preferences = {
    theme:
      current.theme === 'light' || current.theme === 'dark' || current.theme === 'system'
        ? current.theme
        : 'system',
    columns: stringArray(current.columns, defaultPreferences.columns),
    splitDirection: current.splitDirection === 'vertical' ? 'vertical' : 'horizontal',
    splitSize:
      typeof current.splitSize === 'number' && current.splitSize >= 160 && current.splitSize <= 4000
        ? current.splitSize
        : defaultPreferences.splitSize,
    collapsedGroups: stringArray(current.collapsedGroups, []),
    boardCompact: current.boardCompact === true,
    collapsedBoardColumns: stringArray(current.collapsedBoardColumns, []),
    collapsedBoardParents: stringArray(current.collapsedBoardParents, []),
    boardHighlightRemote: current.boardHighlightRemote !== false,
    sidebarWidth: sidebarWidth(current.sidebarWidth),
    sidebarCollapsed: current.sidebarCollapsed === true,
  }
  preferenceSetting().set(allowed)
}

export function originStabilityWarning(originStable: boolean): string | undefined {
  if (originStable) return undefined
  return 'This daemon is using a temporary browser origin; bookmarks and preferences may not persist.'
}

function cloneDefaults(): Preferences {
  return {
    ...defaultPreferences,
    columns: [...defaultPreferences.columns],
    collapsedGroups: [...defaultPreferences.collapsedGroups],
    collapsedBoardColumns: [...defaultPreferences.collapsedBoardColumns],
    collapsedBoardParents: [...defaultPreferences.collapsedBoardParents],
  }
}

function sidebarWidth(value: unknown): number {
  return typeof value === 'number' && value >= minSidebarWidth && value <= maxSidebarWidth
    ? value
    : defaultPreferences.sidebarWidth
}

function stringArray(value: unknown, fallback: readonly string[]): string[] {
  if (!Array.isArray(value) || !value.every((item) => typeof item === 'string')) {
    return [...fallback]
  }
  return [...new Set(value)].sort()
}
