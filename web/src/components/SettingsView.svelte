<script lang="ts">
  import {
    overlayScrollbars,
    SegmentedControl,
    SettingsSection,
    Tabs,
    type TabItem,
  } from '@kenn-io/kit-ui'
  import type { Snippet } from 'svelte'
  import type { SettingsSection as RouteSettingsSection } from '../lib/router'

  export type SettingsSectionID = RouteSettingsSection | 'credentials'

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
    search: Snippet
    credentials: Snippet
    access: Snippet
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
    search,
    credentials,
    access,
  }: Props = $props()

  let accessVisited = $state(false)
  $effect(() => {
    if (!accessAvailable) accessVisited = false
    else if (active === 'access') accessVisited = true
  })

  let tabs = $derived<TabItem[]>([
    { id: 'appearance', label: 'General' },
    { id: 'search', label: 'Search by meaning' },
    ...(backupsAvailable && backups ? [{ id: 'backups', label: 'Backups' }] : []),
    ...(credentialsAvailable ? [{ id: 'credentials', label: 'Credentials' }] : []),
    ...(accessAvailable ? [{ id: 'access', label: 'Teams and visibility' }] : []),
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
          {:else if id === 'search'}
            {@render search()}
          {:else if id === 'credentials'}
            {@render credentials()}
          {/if}
          {#if accessVisited && accessAvailable}
            <div hidden={id !== 'access'}>{@render access()}</div>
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

  @media (min-width: 761px) {
    .settings-view :global(.kit-tabs__list) {
      height: var(--layout-header-h);
      box-sizing: border-box;
    }
  }

  @media (max-width: 760px) {
    .settings-heading {
      display: none;
    }

    .settings-view :global(.kit-tabs__list) {
      width: 100%;
      box-sizing: border-box;
      padding-inline: var(--layout-inset);
      scroll-padding-inline: var(--layout-inset);
    }
  }
</style>
