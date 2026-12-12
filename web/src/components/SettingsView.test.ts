import { cleanup, fireEvent, render, screen, within } from '@testing-library/svelte'
import { createRawSnippet } from 'svelte'
import { afterEach, describe, expect, test, vi } from 'vitest'

import type { SettingsSection } from '../lib/router'
import SettingsView from './SettingsView.svelte'

function text(value: string) {
  return createRawSnippet(() => ({ render: () => `<p>${value}</p>` }))
}

function renderView(
  active: SettingsSection,
  backupsAvailable: boolean,
  onSelect: (section: SettingsSection) => void = vi.fn(),
) {
  return render(SettingsView, {
    props: {
      active,
      theme: 'system',
      onThemeChange: vi.fn(),
      credentialsAvailable: false,
      accessAvailable: false,
      backupsAvailable,
      onSelect,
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

function categoryNav() {
  return within(screen.getByRole('navigation', { name: 'Settings' }))
}

describe('SettingsView', () => {
  afterEach(cleanup)

  test.each([
    ['appearance', false, 'General'],
    ['backups', true, 'Backups'],
    ['attachments', true, 'Attachments'],
  ] as const)(
    'renders %s with backups available: %s',
    (active, backupsAvailable, selectedLabel) => {
      const { container } = renderView(active, backupsAvailable)
      const nav = categoryNav()
      const labels = nav.getAllByRole('button').map((button) => button.textContent?.trim())
      expect(labels).toEqual(
        backupsAvailable
          ? ['General', 'Search by meaning', 'Backups', 'Attachments']
          : ['General', 'Search by meaning'],
      )
      expect(nav.getByRole('button', { name: selectedLabel }).getAttribute('aria-current')).toBe(
        'true',
      )
      expect(container.querySelector('.kit-settings--top')).not.toBeNull()
      const panel = within(container.querySelector<HTMLElement>('.kit-settings__panel')!)
      if (active === 'appearance') {
        expect(panel.getByRole('radiogroup', { name: 'Theme' })).not.toBeNull()
        expect(panel.getByText('Time zone row')).not.toBeNull()
      } else {
        expect(
          panel.getByText(active === 'backups' ? 'Backup rows' : 'Docbank rows'),
        ).not.toBeNull()
      }
    },
  )

  test('selecting a category reports its section', async () => {
    const onSelect = vi.fn()
    renderView('appearance', true, onSelect)
    await fireEvent.click(categoryNav().getByRole('button', { name: 'Backups' }))
    expect(onSelect).toHaveBeenCalledWith('backups')
  })

  test('an unavailable section shows General and clicking General reports it', async () => {
    const onSelect = vi.fn()
    renderView('backups', false, onSelect)
    const general = categoryNav().getByRole('button', { name: 'General' })
    expect(general.getAttribute('aria-current')).toBe('true')
    await fireEvent.click(general)
    expect(onSelect).toHaveBeenCalledWith('appearance')
  })
})
