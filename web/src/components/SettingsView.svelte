<script lang="ts">
  import {
    overlayScrollbars,
    SegmentedControl,
    SettingsSection,
    Tabs,
    type TabItem,
  } from '@kenn-io/kit-ui'
  import type { Snippet } from 'svelte'
  import type { SettingsSectionID } from '../lib/router'

  interface Props {
    active: SettingsSectionID
    theme: 'light' | 'dark' | 'system'
    onThemeChange: (theme: 'light' | 'dark' | 'system') => void
    credentialsAvailable: boolean
    accessAvailable: boolean
    /** Shows the Backups tab; pass when this session can administer the daemon. */
    backupsAvailable?: boolean
    onSelect: (section: SettingsSectionID) => void
    /** Rows after Theme in General, such as the time zone. */
    general?: Snippet
    backups?: Snippet
    /** Shown in an Attachments tab after Backups, when Backups is available. */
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

  let tabs = $derived<TabItem[]>([
    { id: 'appearance', label: 'General' },
    { id: 'search', label: 'Search by meaning' },
    ...(backupsAvailable && backups ? [{ id: 'backups', label: 'Backups' }] : []),
    ...(backupsAvailable && attachments ? [{ id: 'attachments', label: 'Attachments' }] : []),
    ...(credentialsAvailable || accessAvailable ? [{ id: 'access', label: 'Access' }] : []),
  ])

  let settingsView: HTMLDivElement | undefined = $state()
  let tabList: HTMLDivElement | undefined = $state()
  $effect(() => {
    void tabs
    // Selection effects can run after arrow keys move focus to an unselected tab.
    // Keep that focused tab visible while the user navigates the strip.
    const selected = tabList?.querySelector<HTMLElement>(`[data-tab-id="${active}"]`)
    const focused = tabList?.contains(document.activeElement)
      ? document.activeElement?.closest<HTMLElement>('[data-tab-id]')
      : undefined
    const target = focused ?? selected
    target?.scrollIntoView({ block: 'nearest', inline: 'nearest' })
  })
</script>

<div class="settings-view" bind:this={settingsView}>
  <h2 class="settings-heading">Settings</h2>
  <div
    class="settings-scroll"
    {@attach overlayScrollbars({ axis: 'y', host: settingsView, insetTop: tabList })}
  >
    <Tabs
      {tabs}
      bind:value={() => active, (next) => onSelect(next as SettingsSectionID)}
      ariaLabel="Settings"
      activation="manual"
      bind:listElement={tabList}
      tabAttributes={(item, selected) => ({
        // General can be selected as a fallback while the URL still names an unavailable section.
        // Tabs skips selection callbacks for the selected tab, so clicking it must update the URL.
        onclick: selected ? () => onSelect(item.id as SettingsSectionID) : undefined,
        onfocus: (event) =>
          event.currentTarget.scrollIntoView({ block: 'nearest', inline: 'nearest' }),
      })}
    >
      {#snippet children(id)}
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
    </Tabs>
  </div>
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

  .settings-heading {
    display: flex;
    align-items: center;
    flex: none;
    width: min(720px, calc(100% - 2 * var(--layout-inset)));
    height: var(--layout-header-h);
    margin: 0 auto;
    color: var(--text-primary);
    font-size: var(--font-size-lg);
    font-weight: 650;
  }

  .settings-scroll {
    flex: 1 1 auto;
    min-width: 0;
    min-height: 0;
    overflow-y: auto;
  }

  .settings-scroll > :global(.kit-tabs) {
    display: flex;
    flex-direction: column;
    min-width: 0;
  }

  .settings-view :global(.kit-tabs__list) {
    position: sticky;
    z-index: 1;
    top: 0;
    flex: none;
    width: min(720px, calc(100% - 2 * var(--layout-inset)));
    margin: 0 auto;
    background: var(--bg-surface);
  }

  .settings-view :global(.kit-tabs__tab:first-child) {
    padding-left: 0;
  }

  .settings-view :global(.kit-tabs__tab:first-child::after) {
    left: 0;
    right: var(--space-4);
  }

  .settings-content {
    display: flex;
    flex-direction: column;
    gap: var(--space-7);
    max-width: calc(720px + 2 * var(--layout-inset));
    box-sizing: border-box;
    margin: 0 auto;
    padding: 0 var(--layout-inset) var(--space-8);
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

  @media (min-width: 761px) {
    .settings-view :global(.kit-tabs__list) {
      height: var(--layout-header-h);
      box-sizing: border-box;
    }
  }

  @media (max-width: 760px) {
    .settings-view :global(.inline-field) {
      flex-wrap: wrap;
    }
    .settings-heading {
      display: none;
    }

    /* Tabs wrap to a second row so no label is cut off at the strip's edge. */
    .settings-view :global(.kit-tabs__list) {
      flex-wrap: wrap;
      width: 100%;
      box-sizing: border-box;
      padding-inline: var(--layout-inset);
      scroll-padding-inline: var(--layout-inset);
    }

    /* Every row starts its label at the inset, as the first tab does. */
    .settings-view :global(.kit-tabs__tab) {
      padding-left: 0;
      padding-right: calc(2 * var(--space-4));
    }

    .settings-view :global(.kit-tabs__tab::after),
    .settings-view :global(.kit-tabs__tab:first-child::after) {
      left: 0;
      right: calc(2 * var(--space-4));
    }
  }
</style>
