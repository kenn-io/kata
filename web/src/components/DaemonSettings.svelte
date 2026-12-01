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
  }

  let { part, postFetch }: Props = $props()

  const pollMs = 2000
  const restartWaitMs = 120_000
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
  let keep = $state<number | null>(null)
  // The values a restarted daemon must report before the save counts as done.
  let expected = $state<DaemonSettings>()
  let restartDeadline = 0
  let saving = $state(false)
  let saved = $state(false)
  let error = $state<string>()
  let folderInvalid = $state(false)
  let page: AbortController | undefined
  let timer: ReturnType<typeof setTimeout> | undefined

  let restarting = $derived(saving || expected !== undefined)
  let locked = $derived(part === 'backups' && settings?.backup_locked === true)
  let blocked = $derived(settings?.can_change === false)
  let disabled = $derived(restarting || locked || blocked)
  let retainCount = $derived(count(settings?.backup.retain ?? ''))
  let enabled = $derived(dir.trim() !== '')
  let keepValid = $derived(
    keep === null ? retainCount === undefined : Number.isInteger(keep) && keep >= 1,
  )
  let next = $derived(settings ? proposed(settings) : undefined)
  let dirty = $derived(!!settings && !!next && !matches(settings, next))
  let canSave = $derived(dirty && !disabled && (part === 'general' || !enabled || keepValid))
  let intervalOptions = $derived(
    intervals.some((option) => option.value === interval)
      ? intervals
      : [...intervals, { value: interval, label: `Every ${interval}` }],
  )
  let keepNote = $derived(
    enabled && !locked && !blocked && keep === null && retainCount === undefined
      ? `Blank keeps backups for ${age(settings?.backup.retain || '720h')}.`
      : undefined,
  )
  let zones = $derived(timeZoneOptions())

  $effect(() => {
    const abort = new AbortController()
    page = abort
    untrack(() => void load())
    return () => {
      abort.abort()
      clearTimeout(timer)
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
    folderInvalid = false
  }

  // The settings a daemon reports once this part's save applies.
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
        : { dir: '', interval: '', retain: '' },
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

  async function read(signal: AbortSignal): Promise<DaemonSettings | undefined> {
    const response = await orvalFetch<getDaemonSettingsResponse>(
      getGetDaemonSettingsUrl(),
      { signal: AbortSignal.any([signal, AbortSignal.timeout(pollMs * 5)]) },
      postFetch,
    )
    return response.status === 200 ? response.data : undefined
  }

  async function load(): Promise<void> {
    if (!page) return
    const signal = page.signal
    let current: DaemonSettings | undefined
    try {
      current = await read(signal)
    } catch {
      // Shown as a load failure below.
    }
    if (signal.aborted) return
    loading = false
    if (current) adopt(current)
    else loadFailed = true
  }

  async function poll(): Promise<void> {
    clearTimeout(timer)
    if (!page || page.signal.aborted || !expected) return
    const signal = page.signal
    let current: DaemonSettings | undefined
    try {
      current = await read(signal)
    } catch {
      // The daemon is restarting.
    }
    if (signal.aborted || !expected) return
    if (current?.restart_error) {
      expected = undefined
      error = current.restart_error
      adopt(current)
      return
    }
    if (current && matches(current, expected)) {
      expected = undefined
      saved = true
      adopt(current)
      return
    }
    if (Date.now() >= restartDeadline) {
      expected = undefined
      error = "Couldn't reconnect. Refresh this page and try again."
      return
    }
    timer = setTimeout(() => void poll(), pollMs)
  }

  async function save(): Promise<void> {
    if (!page || !settings || !next || !canSave) return
    if (!confirm('Save and restart this server? Everyone using it disconnects briefly.')) return
    const signal = page.signal
    const want = next
    const body: DaemonSettingsInput =
      part === 'general'
        ? { timezone: want.timezone }
        : {
            backup: {
              dir: want.backup.dir,
              interval: want.backup.interval,
              ...(want.backup.dir && keep !== null ? { keep } : {}),
            },
          }
    saving = true
    saved = false
    error = undefined
    folderInvalid = false
    let response: saveDaemonSettingsResponse | undefined
    try {
      response = await orvalFetch<saveDaemonSettingsResponse>(
        getSaveDaemonSettingsUrl(),
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(body),
          signal: AbortSignal.any([signal, AbortSignal.timeout(pollMs * 5)]),
        },
        postFetch,
      )
    } catch {
      // A lost response can mean the daemon is already restarting.
    }
    saving = false
    if (signal.aborted) return
    if (response && response.status !== 202) {
      const message = response.data?.error?.message
      error = message
        ? message.charAt(0).toUpperCase() + message.slice(1) + (/[.!?]$/.test(message) ? '' : '.')
        : "Couldn't save. Try again."
      folderInvalid =
        part === 'backups' &&
        response.status === 422 &&
        response.data?.error?.data?.field === 'backup.dir'
      return
    }
    expected = want
    restartDeadline = Date.now() + restartWaitMs
    timer = setTimeout(() => void poll(), pollMs)
  }

  function edited(): void {
    saved = false
    error = undefined
    folderInvalid = false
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
  {/if}
{/snippet}

{#snippet footer()}
  {#if locked}
    <p class="settings-note settings-indent">Set by this server's environment.</p>
  {:else if blocked}
    <p class="settings-note settings-indent">This server can't restart itself from here.</p>
  {/if}
  {#if error}
    <div class="settings-indent">
      <Notice variant="inline" live tone="error" icon={errorIcon} message={error} />
    </div>
  {/if}
  {#if !locked && !blocked && (part === 'backups' || dirty || restarting)}
    <div class="settings-actions settings-indent">
      <Button
        tone="info"
        surface="solid"
        label={restarting ? 'Restarting…' : 'Save and restart'}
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
      <div class="settings-row">
        <span>Time zone</span>
        <Typeahead
          options={zones}
          value={timezone}
          fallbackLabel="UTC (default)"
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
        <div class="settings-row folder-row">
          <label for="backup-folder">Folder</label>
          <TextInput
            id="backup-folder"
            block
            value={dir}
            placeholder="Blank turns backups off"
            invalid={folderInvalid}
            {disabled}
            oninput={(value) => {
              dir = value
              edited()
            }}
          />
        </div>
        <div class="settings-row">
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
              invalid={enabled && !keepValid}
              disabled={disabled || !enabled}
              oninput={(value) => {
                keep = value
                edited()
              }}
            />
            <span>newest backups</span>
          </div>
        </div>
        {#if keepNote}
          <p class="settings-note settings-indent">{keepNote}</p>
        {/if}
        {@render footer()}
      </div>
    {:else}
      {@render status()}
    {/if}
  </SettingsSection>
{/if}

<style>
  .daemon-settings {
    display: grid;
    gap: var(--space-4);
    min-width: 0;
  }

  .keep {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    color: var(--text-secondary);
  }

  /* Matches the body-size selects in the rows below it. */
  .daemon-settings {
    --typeahead-control-font-size: var(--font-size-md);
  }

  /* Folders run long, so the field takes up to 360px and shrinks on phones. */
  .daemon-settings .folder-row {
    grid-template-columns: minmax(min-content, var(--layout-settings-label-w)) minmax(0, 360px);
  }

  .daemon-settings :global(.backup-keep) {
    width: 72px;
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

  .settings-note {
    margin-block: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    line-height: 1.45;
  }

  @media (max-width: 640px) {
    .settings-indent {
      margin-left: 0;
    }
  }
</style>
