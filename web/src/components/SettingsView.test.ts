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
      attachments: text('Docbank rows'),
      search: text('Search rows'),
      credentials: text('Credential rows'),
      access: text('Access rows'),
      accessNotice: text('Access notice'),
    },
  })
}

describe('SettingsView', () => {
  afterEach(cleanup)

  test.each([
    ['appearance', false],
    ['backups', true],
    ['attachments', true],
  ] as const)('renders %s with backups available: %s', (active, backupsAvailable) => {
    renderView(active, backupsAvailable)
    const tabs = screen.getAllByRole('tab').map((tab) => tab.textContent?.trim())
    expect(tabs).toEqual(
      backupsAvailable
        ? ['General', 'Search by meaning', 'Backups', 'Attachments']
        : ['General', 'Search by meaning'],
    )
    const panel = screen.getByRole('tabpanel')
    if (active === 'appearance') {
      expect(within(panel).getByRole('radiogroup', { name: 'Theme' })).not.toBeNull()
      expect(within(panel).getByText('Time zone row')).not.toBeNull()
    } else
      expect(
        within(panel).getByText(active === 'backups' ? 'Backup rows' : 'Docbank rows'),
      ).not.toBeNull()
  })
})
