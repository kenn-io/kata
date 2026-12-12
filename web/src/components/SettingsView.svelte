<script lang="ts">
  import {
    SegmentedControl,
    SettingsLayout,
    SettingsSection,
    type SettingsCategory,
  } from '@kenn-io/kit-ui'
  import type { Snippet } from 'svelte'
  import type { SettingsSectionID } from '../lib/router'

  interface Props {
    active: SettingsSectionID
    theme: 'light' | 'dark' | 'system'
    onThemeChange: (theme: 'light' | 'dark' | 'system') => void
    credentialsAvailable: boolean
    accessAvailable: boolean
    /** Shows the Backups category; pass when this session can administer the daemon. */
    backupsAvailable?: boolean
    onSelect: (section: SettingsSectionID) => void
    /** Rows after Theme in General, such as the time zone. */
    general?: Snippet
    backups?: Snippet
    /** Shown in an Attachments category after Backups, when Backups is available. */
    attachments?: Snippet
    search: Snippet
    credentials: Snippet
    access: Snippet
    accessNotice: Snippet
  }

  let {
    active,
    theme,
    onThemeChange,
    credentialsAvailable,
    accessAvailable,
    backupsAvailable = false,
    onSelect,
    general,
    backups,
    attachments,
    search,
    credentials,
    access,
    accessNotice,
  }: Props = $props()

  let accessVisited = $state(false)
  $effect(() => {
    if (!accessAvailable && !credentialsAvailable) accessVisited = false
    else if (active === 'access') accessVisited = true
  })

  // Tab alone leaves a pill half past the row's edge; scroll it in with the
  // gutter. The layout reveals the selected pill itself.
  function keepFocusedPillInView(event: FocusEvent) {
    const pill = (event.target as HTMLElement).closest<HTMLElement>('.kit-settings__nav-item')
    pill?.scrollIntoView({ block: 'nearest', inline: 'nearest' })
  }

  let categories = $derived<SettingsCategory[]>([
    { id: 'appearance', label: 'General' },
    { id: 'search', label: 'Search by meaning' },
    ...(backupsAvailable && backups ? [{ id: 'backups', label: 'Backups' }] : []),
    ...(backupsAvailable && attachments ? [{ id: 'attachments', label: 'Attachments' }] : []),
    ...(credentialsAvailable || accessAvailable ? [{ id: 'access', label: 'Access' }] : []),
  ])

  let container = $state<HTMLDivElement>()
  $effect(() => {
    void active
    void categories
    container
      ?.querySelector<HTMLElement>('.kit-settings__nav-item[aria-current="true"]')
      ?.scrollIntoView({ block: 'nearest', inline: 'nearest' })
  })
</script>

<div class="settings-view" bind:this={container} onfocusin={keepFocusedPillInView}>
  <h2 class="settings-heading">Settings</h2>
  <SettingsLayout
    {categories}
    title=""
    categoriesPlacement="top"
    bind:active={() => active, (next) => onSelect(next as SettingsSectionID)}
  >
    {#snippet panel(id)}
      <div class="settings-content">
        {#if id === 'appearance'}
          <SettingsSection title="General">
            <div class="settings-row">
              <span>Theme</span>
              <SegmentedControl
                ariaLabel="Theme"
                value={theme}
                options={[
                  { value: 'light', label: 'Light' },
                  { value: 'dark', label: 'Dark' },
                  { value: 'system', label: 'System' },
                ]}
                onchange={(value) => onThemeChange(value as 'light' | 'dark' | 'system')}
              />
            </div>
            {@render general?.()}
          </SettingsSection>
        {:else if id === 'backups'}
          {@render backups?.()}
        {:else if id === 'attachments'}
          {@render attachments?.()}
        {:else if id === 'search'}
          {@render search()}
        {/if}
        {#if id === 'access' || accessVisited}
          <div class="access-sections" hidden={id !== 'access'}>
            {@render accessNotice()}
            {#if credentialsAvailable}{@render credentials()}{/if}
            {#if accessAvailable}{@render access()}{/if}
          </div>
        {/if}
      </div>
    {/snippet}
  </SettingsLayout>
</div>

<style>
  .settings-view {
    display: flex;
    flex-direction: column;
    flex: 1 1 auto;
    min-width: 0;
    min-height: 0;
    overflow: hidden;
    background: var(--bg-surface);
  }

  /* The heading, the pills, and the section share one left edge: the gutter
   * the pill row and the panel both use. */
  .settings-heading {
    display: flex;
    align-items: center;
    flex: none;
    height: var(--layout-header-h);
    margin: 0;
    padding: 0 var(--space-6);
    color: var(--text-primary);
    font-size: var(--font-size-lg);
    font-weight: 650;
  }

  @media (max-width: 760px) {
    .settings-heading {
      display: none;
    }
  }

  .settings-view :global(.kit-settings) {
    background: var(--bg-surface);
  }

  /* Kata keeps its categories in one horizontal strip above the panel. */
  .settings-view :global(.kit-settings--top .kit-settings__sidebar) {
    flex-wrap: nowrap;
    overflow-y: hidden;
    max-height: none;
  }

  .settings-view :global(.kit-settings--top .kit-settings__nav) {
    flex: none;
    flex-wrap: nowrap;
    gap: 2px;
    padding: 2px;
  }

  .settings-view :global(.kit-settings--top .kit-settings__nav-item) {
    white-space: nowrap;
    overflow-wrap: normal;
  }

  /* The panel supplies the gutters. The column is the same width on every
   * category and starts at the pills' left edge. */
  .settings-content {
    display: flex;
    flex-direction: column;
    gap: var(--space-7);
    width: 100%;
    max-width: 720px;
    box-sizing: border-box;
    margin: 0;
  }

  /* A focused pill keeps the row's gutter beside it. */
  .settings-view :global(.kit-settings__nav-item) {
    scroll-margin-inline: var(--space-6);
  }

  .access-sections:not([hidden]) {
    display: grid;
    gap: var(--space-7);
  }

  .settings-view :global(.settings-title-action) {
    position: absolute;
    top: 0;
    right: 0;
    display: flex;
    align-items: center;
    height: var(--layout-header-h);
  }

  .settings-view :global(.settings-title-action .kit-button) {
    gap: var(--space-2);
  }

  /* A settings row: a 160px label column with its control right after it. */
  .settings-view :global(.settings-row) {
    display: grid;
    grid-template-columns: minmax(min-content, var(--layout-settings-label-w)) auto;
    justify-content: start;
    align-items: center;
    min-height: 40px;
  }

  .settings-view :global(.kit-settings-section) {
    position: relative;
    border: 0;
    border-radius: 0;
    background: transparent;
  }

  .settings-view :global(.kit-settings-section__header) {
    display: flex;
    flex-direction: column;
    justify-content: center;
    box-sizing: border-box;
    min-height: var(--layout-header-h);
    padding: 0;
  }

  .settings-view :global(.kit-settings-section__title) {
    font-size: var(--font-size-lg);
    line-height: 16px;
  }

  /* Selects read like the rest of the row: regular weight, body size. */
  .settings-view :global(.kit-select-dropdown__trigger) {
    font-size: var(--font-size-md);
    font-weight: 400;
  }

  .settings-view :global(.kit-settings-section__body) {
    gap: var(--space-4);
    padding: var(--space-4) 0 0;
  }

  .settings-view :global(.text-action),
  .settings-view :global(.add-row) {
    border: 0;
    background: none;
    color: var(--text-secondary);
    font: inherit;
    font-size: var(--font-size-md);
    cursor: pointer;
  }

  .settings-view :global(.text-action) {
    padding: 2px var(--space-3);
    border-radius: var(--radius-sm);
  }

  .settings-view :global(.text-action):hover:not(:disabled) {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }

  .settings-view :global(.text-action):disabled,
  .settings-view :global(.add-row):disabled {
    cursor: wait;
    opacity: var(--opacity-disabled);
  }

  .settings-view :global(.add-row) {
    display: inline-flex;
    align-items: center;
    gap: var(--space-2);
    width: fit-content;
    min-height: 32px;
    padding: 0;
  }

  .settings-view :global(.add-row):hover:not(:disabled) {
    color: var(--text-primary);
  }

  .settings-view :global(.inline-field) {
    display: flex;
    align-items: center;
    gap: var(--space-4);
  }

  .settings-view :global(.inline-field input) {
    box-sizing: border-box;
    width: var(--layout-settings-select-w);
    max-width: 100%;
    padding: 6px 10px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-primary);
    color: var(--text-primary);
    font: inherit;
  }

  @media (max-width: 760px) {
    .settings-view :global(.inline-field) {
      flex-wrap: wrap;
    }
  }
</style>
