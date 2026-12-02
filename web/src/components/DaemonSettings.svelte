<script lang="ts">
  import CircleAlertIcon from '@lucide/svelte/icons/circle-alert'
  import {
    Button,
    Notice,
    NumberInput,
    SelectDropdown,
    SettingsSection,
    TextInput,
    Typeahead,
    type SelectDropdownOption,
    type TypeaheadOption,
  } from '@kenn-io/kit-ui'
  import { untrack } from 'svelte'

  import { orvalFetch } from '../lib/api/client'
  import {
    getGetDaemonSettingsUrl,
    getSaveDaemonSettingsUrl,
    type DaemonSettings,
    type DaemonSettingsInput,
    type getDaemonSettingsResponse,
    type saveDaemonSettingsResponse,
  } from '../lib/api/generated'

  interface Props {
    /** General renders the time zone row for Settings' General section;
     * Backups renders its own section. */
    part: 'general' | 'backups'
    /**
     * Reads and saves on the daemon serving this page, bypassing the daemon
     * switcher's proxy, which refuses both.
     */
    postFetch: typeof fetch
    /** False while the page's daemon authority is away; edits stay and saves wait. */
    authorized?: boolean
    /** Runs after the daemon applies a new time zone. */
    onSaved?: () => void
  }

  let { part, postFetch, authorized = true, onSaved }: Props = $props()

  const requestTimeoutMs = 10_000
  const intervals: SelectDropdownOption[] = [
    { value: '1h', label: 'Every hour' },
    { value: '6h', label: 'Every 6 hours' },
    { value: '12h', label: 'Every 12 hours' },
    { value: '24h', label: 'Every day' },
    { value: '168h', label: 'Every week' },
  ]

  let settings = $state<DaemonSettings>()
  let loading = $state(true)
  let loadFailed = $state(false)
  let timezone = $state('')
  let dir = $state('')
  let interval = $state('24h')
  let intervalOptions = $derived(
    intervals.some((option) => option.value === interval)
      ? intervals
      : [...intervals, { value: interval, label: interval }],
  )
  let keep = $state<number | null>(null)
  let saving = $state(false)
  let saved = $state(false)
  let error = $state<string>()
  // The field the daemon refused, as it names it, such as backup.dir.
  let refused = $state<string>()
  let page: AbortController | undefined
  let loadVersion = 0

  let locked = $derived(part === 'backups' && settings?.backup_locked === true)
  let disabled = $derived(saving || locked)
  let retainCount = $derived(count(settings?.backup.retain ?? ''))
  let enabled = $derived(dir.trim() !== '')
  let keepValid = $derived(
    keep === null ? retainCount === undefined : Number.isInteger(keep) && keep >= 1,
  )
  let next = $derived(settings ? proposed(settings) : undefined)
  let dirty = $derived(!!settings && !!next && !matches(settings, next))
  let canSave = $derived(
    dirty && !disabled && authorized && (part === 'general' || !enabled || keepValid),
  )
  let keepNote = $derived(
    enabled && !locked && keep === null && retainCount === undefined
      ? `Blank keeps backups for ${age(settings?.backup.retain || '720h')}.`
      : undefined,
  )
  let zones = $derived(timeZoneOptions())

  $effect(() => {
    const abort = new AbortController()
    page = abort
    untrack(() => void load())
    const refresh = () => {
      if (!dirty && !saving && authorized) void load()
    }
    window.addEventListener('focus', refresh)
    return () => {
      window.removeEventListener('focus', refresh)
      abort.abort()
    }
  })

  function count(retain: string): number | undefined {
    return /^\s*\d+\s*$/.test(retain) && Number(retain) > 0 ? Number(retain) : undefined
  }

  function age(retain: string): string {
    const hours = /^(\d+)h(?:0m(?:0s)?)?$/.exec(retain.trim())
    if (!hours) return retain
    const value = Number(hours[1])
    if (value % 24 !== 0) return value === 1 ? '1 hour' : `${value} hours`
    return value === 24 ? '1 day' : `${value / 24} days`
  }

  function timeZoneOptions(): TypeaheadOption[] {
    const local = Intl.DateTimeFormat().resolvedOptions().timeZone
    const all =
      typeof Intl.supportedValuesOf === 'function' ? Intl.supportedValuesOf('timeZone') : []
    const names = [...new Set([local, 'UTC', ...all, timezone].filter(Boolean))]
    return names.map((name) => ({
      name,
      label: name,
      ...(name === local ? { meta: 'This browser' } : {}),
    }))
  }

  function adopt(current: DaemonSettings): void {
    settings = current
    timezone = current.timezone
    dir = current.backup.dir
    interval = current.backup.interval || '24h'
    keep = count(current.backup.retain) ?? null
    refused = undefined
  }

  // The settings the daemon reports once this part's save applies.
  function proposed(current: DaemonSettings): DaemonSettings {
    if (part === 'general') return { ...current, timezone }
    const folder = dir.trim()
    return {
      ...current,
      backup: folder
        ? {
            dir: folder,
            interval,
            retain: keep === null ? current.backup.retain : String(keep),
          }
        : { ...current.backup, dir: '' },
    }
  }

  function matches(current: DaemonSettings, want: DaemonSettings): boolean {
    if (part === 'general') return current.timezone === want.timezone
    return (
      current.backup.dir === want.backup.dir &&
      current.backup.interval === want.backup.interval &&
      current.backup.retain.trim() === want.backup.retain.trim()
    )
  }

  async function load(): Promise<void> {
    if (!page) return
    const signal = page.signal
    const version = ++loadVersion
    loading = true
    loadFailed = false
    let current: DaemonSettings | undefined
    try {
      const response = await orvalFetch<getDaemonSettingsResponse>(
        getGetDaemonSettingsUrl(),
        { signal: AbortSignal.any([signal, AbortSignal.timeout(requestTimeoutMs)]) },
        postFetch,
      )
      if (response.status === 200) current = response.data
    } catch {
      // Shown as a load failure below.
    }
    if (signal.aborted || version !== loadVersion) return
    loading = false
    if (current) {
      if (!dirty) adopt(current)
    } else loadFailed = true
  }

  async function save(): Promise<void> {
    if (!page || !settings || !next || !canSave) return
    const signal = page.signal
    const want = next
    const body: DaemonSettingsInput =
      part === 'general'
        ? { timezone: want.timezone }
        : {
            backup: {
              dir: want.backup.dir,
              interval: want.backup.dir ? want.backup.interval : '',
              ...(want.backup.dir && keep !== null ? { keep } : {}),
            },
          }
    ++loadVersion
    loading = false
    saving = true
    saved = false
    error = undefined
    refused = undefined
    let response: saveDaemonSettingsResponse | undefined
    try {
      response = await orvalFetch<saveDaemonSettingsResponse>(
        getSaveDaemonSettingsUrl(),
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(body),
          signal: AbortSignal.any([signal, AbortSignal.timeout(requestTimeoutMs)]),
        },
        postFetch,
      )
    } catch {
      // Shown as a failed save below.
    }
    saving = false
    if (signal.aborted) return
    if (response?.status === 200) {
      const moved = response.data.timezone !== settings.timezone
      adopt(response.data)
      saved = true
      if (moved) onSaved?.()
      return
    }
    const failure = response?.data as
      | { error?: { message?: string; data?: { field?: unknown } } }
      | undefined
    const message = failure?.error?.message
    error = message
      ? message.charAt(0).toUpperCase() + message.slice(1) + (/[.!?]$/.test(message) ? '' : '.')
      : "Couldn't save. Try again."
    const field = failure?.error?.data?.field
    // The daemon reports field errors as 400; the generated type still says 422.
    const status: number | undefined = response?.status
    refused = (status === 400 || status === 422) && typeof field === 'string' ? field : undefined
  }

  function edited(): void {
    saved = false
    error = undefined
    refused = undefined
  }
</script>

{#snippet errorIcon()}<CircleAlertIcon />{/snippet}

{#snippet status()}
  {#if loading}
    <p class="settings-note" role="status">Loading…</p>
  {:else if loadFailed}
    <Notice
      variant="inline"
      live
      tone="error"
      icon={errorIcon}
      message={part === 'general' ? "Couldn't load the time zone." : "Couldn't load backups."}
    />
    <Button label="Try again" onclick={() => void load()} />
  {/if}
{/snippet}

{#snippet footer()}
  {#if locked}
    <p class="settings-note settings-indent">Set by this server's environment.</p>
  {/if}
  {#if error && !(part === 'backups' && (refused === 'backup.dir' || refused === 'backup.keep'))}
    <div class="settings-indent settings-error">
      <Notice variant="inline" live tone="error" icon={errorIcon} message={error} />
    </div>
  {/if}
  {#if !locked && (part === 'backups' || dirty || saving)}
    <div class="settings-actions settings-indent">
      <Button
        tone="info"
        surface="solid"
        label={saving ? 'Saving…' : 'Save'}
        disabled={!canSave}
        onclick={() => void save()}
      />
      {#if saved && !dirty}
        <span class="settings-note" role="status">Saved</span>
      {/if}
    </div>
  {:else if saved}
    <p class="settings-note settings-indent" role="status">Saved</p>
  {/if}
{/snippet}

{#if part === 'general'}
  {#if settings}
    <div class="daemon-settings">
      <div class="settings-row control-row">
        <span>Time zone</span>
        <Typeahead
          options={zones}
          value={timezone}
          fallbackLabel="Not set"
          allowClear
          clearLabel="Not set"
          placeholder="Time zone"
          {disabled}
          onselect={(value) => {
            timezone = value
            edited()
          }}
        />
      </div>
      {@render footer()}
    </div>
  {:else}
    {@render status()}
  {/if}
{:else}
  <SettingsSection title="Backups">
    {#if settings}
      <div class="daemon-settings">
        <div class="settings-row control-row">
          <label for="backup-folder">Folder</label>
          <TextInput
            id="backup-folder"
            class="backup-folder"
            block
            value={dir}
            placeholder="Blank turns backups off"
            invalid={refused === 'backup.dir'}
            {disabled}
            oninput={(value) => {
              dir = value
              edited()
            }}
          />
        </div>
        {#if error && refused === 'backup.dir'}
          <div class="settings-indent settings-error">
            <Notice variant="inline" live tone="error" icon={errorIcon} message={error} />
          </div>
        {/if}
        <div class="settings-row control-row">
          <span>How often</span>
          <SelectDropdown
            title="How often"
            value={interval}
            options={intervalOptions}
            disabled={disabled || !enabled}
            onchange={(value) => {
              interval = value
              edited()
            }}
          />
        </div>
        <div class="settings-row">
          <label for="backup-keep">Keep</label>
          <div class="keep">
            <NumberInput
              id="backup-keep"
              class="backup-keep"
              value={keep}
              min={1}
              invalid={(enabled && !keepValid) || refused === 'backup.keep'}
              disabled={disabled || !enabled}
              oninput={(value) => {
                keep = value
                edited()
              }}
            />
            <span>newest backups</span>
          </div>
        </div>
        {#if error && refused === 'backup.keep'}
          <div class="settings-indent settings-error">
            <Notice variant="inline" live tone="error" icon={errorIcon} message={error} />
          </div>
        {/if}
        {#if keepNote}
          <p class="settings-note settings-indent">{keepNote}</p>
        {/if}
        {#if settings.backup.error}
          <div class="settings-indent settings-error">
            <Notice
              variant="inline"
              tone="error"
              icon={errorIcon}
              message={`Last backup failed: ${settings.backup.error}`}
            />
          </div>
        {/if}
        {@render footer()}
      </div>
    {:else}
      {@render status()}
    {/if}
  </SettingsSection>
{/if}

<style>
  /* Typeahead matches the body-size selects in the rows below it. */
  .daemon-settings {
    display: grid;
    gap: var(--space-4);
    min-width: 0;
    --typeahead-control-font-size: var(--font-size-md);
  }

  .keep {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    color: var(--text-secondary);
  }

  .daemon-settings .control-row {
    grid-template-columns: minmax(min-content, var(--layout-settings-label-w)) minmax(0, 360px);
  }

  .control-row :global(.kit-select-dropdown),
  .control-row :global(.kit-typeahead) {
    width: 100%;
    min-width: 0;
    max-width: none;
  }

  .control-row :global(.kit-select-dropdown__trigger) {
    background: var(--bg-surface);
  }

  .daemon-settings :global(.backup-keep) {
    width: 72px;
  }

  .daemon-settings :global(.backup-folder) {
    padding-inline: 8px;
    font-size: var(--font-size-md);
  }

  .settings-actions {
    display: flex;
    align-items: center;
    gap: var(--space-4);
  }

  /* Lines under the rows start where the controls do. */
  .settings-indent {
    margin-left: var(--layout-settings-label-w);
  }

  .settings-error {
    max-width: 360px;
  }

  .settings-note {
    margin-block: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    line-height: 1.45;
  }
</style>
