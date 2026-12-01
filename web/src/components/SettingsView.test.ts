import { cleanup, render, screen, within } from '@testing-library/svelte'
import { createRawSnippet } from 'svelte'
import { afterEach, describe, expect, test, vi } from 'vitest'

import type { SettingsSection } from '../lib/router'
import SettingsView from './SettingsView.svelte'

function text(value: string) {
  return createRawSnippet(() => ({ render: () => `<p>${value}</p>` }))
}

function renderView(active: SettingsSection, backupsAvailable: boolean) {
  return render(SettingsView, {
    props: {
      active,
      theme: 'system',
      onThemeChange: vi.fn(),
      credentialsAvailable: false,
      accessAvailable: false,
      backupsAvailable,
      onSelect: vi.fn(),
      general: text('Time zone row'),
      backups: text('Backup rows'),
      search: text('Search rows'),
      credentials: text('Credential rows'),
      access: text('Access rows'),
    },
  })
}

describe('SettingsView', () => {
  afterEach(cleanup)

  test('General holds Theme and the rows passed for it', () => {
    renderView('appearance', false)
    const tabs = screen.getAllByRole('tab').map((tab) => tab.textContent?.trim())
    expect(tabs).toEqual(['General', 'Search by meaning'])
    const panel = screen.getByRole('tabpanel')
    expect(within(panel).getByRole('radiogroup', { name: 'Theme' })).not.toBeNull()
    expect(within(panel).getByText('Time zone row')).not.toBeNull()
  })

  test('Backups appears when available', () => {
    renderView('backups', true)
    const tabs = screen.getAllByRole('tab').map((tab) => tab.textContent?.trim())
    expect(tabs).toEqual(['General', 'Search by meaning', 'Backups'])
    expect(within(screen.getByRole('tabpanel')).getByText('Backup rows')).not.toBeNull()
  })
})
