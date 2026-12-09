<script lang="ts">
  import CircleAlertIcon from '@lucide/svelte/icons/circle-alert'
  import InfoIcon from '@lucide/svelte/icons/info'
  import PlusIcon from '@lucide/svelte/icons/plus'
  import RefreshCwIcon from '@lucide/svelte/icons/refresh-cw'
  import {
    Avatar,
    Button,
    Checkbox,
    Chip,
    CopyCommand,
    Notice,
    SearchInput,
    SelectDropdown,
    SettingsSection,
    type SelectDropdownOption,
  } from '@kenn-io/kit-ui'
  import { formatRelativeTime as ago } from '@kenn-io/kit-ui/utils/time'

  import { createToken, revokeToken, type TokenOut } from '../lib/api/generated'
  import type { MutationContext, MutationResult } from '../lib/mutations/controller'
  import { formatDay } from '../lib/kata/dates'

  type StateFilter = 'all' | TokenOut['state']
  type ScopeFilter = 'all' | 'scoped' | 'unscoped'

  interface Props {
    tokens: readonly TokenOut[]
    loading: boolean
    error?: string | undefined
    onRefresh: () => void | Promise<void>
    pending?: boolean
    sharedToken?: boolean
    issuedToken?: string | undefined
    onIssued?: ((token: string) => void) | undefined
    onDismissIssued?: (() => void) | undefined
    onMutation?:
      | ((
          draft: unknown,
          mutate: (context: MutationContext) => Promise<MutationResult>,
        ) => Promise<boolean>)
      | undefined
  }

  let {
    tokens,
    loading,
    error = undefined,
    onRefresh,
    pending = false,
    sharedToken = false,
    issuedToken = undefined,
    onIssued = undefined,
    onDismissIssued = undefined,
    onMutation = undefined,
  }: Props = $props()
  let actor = $state('')
  let name = $state('')
  let readOnly = $state(false)
  let creating = $state(false)

  async function create(): Promise<void> {
    const draft = {
      actor: actor.trim(),
      name: name.trim(),
      ...(readOnly ? { access: 'read' as const } : {}),
    }
    if (!draft.actor || !onMutation || pending || issuedToken) return
    const reportIssued = onIssued
    const saved = await onMutation(draft, async (context) => {
      const response = await createToken(draft, {
        headers: context.headers,
      })
      if (response.status === 200) reportIssued?.(response.data.plaintext)
      return response
    })
    if (saved) {
      actor = ''
      name = ''
      readOnly = false
      creating = false
      await onRefresh()
    }
  }

  async function revoke(token: TokenOut): Promise<void> {
    if (!onMutation || pending || !confirm(`Revoke ${token.name || token.actor}?`)) return
    if (
      await onMutation({ id: token.id }, (context) =>
        revokeToken({ id: token.id }, { headers: context.headers }),
      )
    )
      await onRefresh()
  }

  const stateOptions: SelectDropdownOption[] = [
    { value: 'all', label: 'Any state' },
    { value: 'live', label: 'Live' },
    { value: 'expired', label: 'Expired' },
    { value: 'revoked', label: 'Revoked' },
  ]
  const scopeOptions: SelectDropdownOption[] = [
    { value: 'all', label: 'Any scope' },
    { value: 'unscoped', label: 'All issues' },
    { value: 'scoped', label: 'One issue subtree' },
  ]

  let stateFilter = $state<StateFilter>('all')
  let scopeFilter = $state<ScopeFilter>('all')
  let search = $state('')
  let visibleTokens = $derived.by(() => {
    const query = search.trim().toLocaleLowerCase()
    return tokens.filter((token) => {
      if (stateFilter !== 'all' && token.state !== stateFilter) return false
      if (scopeFilter === 'scoped' && !token.scope) return false
      if (scopeFilter === 'unscoped' && token.scope) return false
      return (
        !query ||
        token.actor.toLocaleLowerCase().includes(query) ||
        (token.name ?? '').toLocaleLowerCase().includes(query)
      )
    })
  })
  function exact(value: string): string {
    const parsed = new Date(value)
    if (Number.isNaN(parsed.getTime())) return value
    return new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' }).format(
      parsed,
    )
  }
</script>

{#snippet errorIcon()}<CircleAlertIcon />{/snippet}
{#snippet infoIcon()}<InfoIcon />{/snippet}

<div class="credential-audit">
  <SettingsSection title="Tokens">
    <div class="settings-title-action">
      <Button
        size="sm"
        ariaLabel="Refresh credentials"
        disabled={loading}
        onclick={() => void onRefresh()}
      >
        <RefreshCwIcon size={14} aria-hidden="true" />
        <span>Refresh</span>
      </Button>
    </div>

    {#if !error}
      <div class="filters" role="group" aria-label="Credential filters">
        <SelectDropdown
          title="Credential state"
          value={stateFilter}
          options={stateOptions}
          onchange={(value) => {
            stateFilter = value as StateFilter
          }}
        />
        <SelectDropdown
          title="Credential scope"
          value={scopeFilter}
          options={scopeOptions}
          onchange={(value) => {
            scopeFilter = value as ScopeFilter
          }}
        />
        <SearchInput
          value={search}
          size="sm"
          block
          ariaLabel="Search credentials"
          placeholder="Actor or name"
          oninput={(value) => {
            search = value
          }}
        />
      </div>
    {/if}

    {#if onMutation}
      {#if sharedToken}
        <p class="audit-message">
          This server uses one shared token. To create per-person tokens, set <code
            >require_token_identity = true</code
          >
          in <code>[auth]</code> and restart the daemon.
        </p>
      {:else if creating}
        <form
          class="inline-field token-form"
          onsubmit={(event) => {
            event.preventDefault()
            void create()
          }}
        >
          <!-- svelte-ignore a11y_autofocus -->
          <input
            aria-label="Account"
            placeholder="Account"
            bind:value={actor}
            autofocus
            required
            pattern=".*\S.*"
            disabled={pending}
          />
          <input aria-label="Name" placeholder="Name" bind:value={name} disabled={pending} />
          <Checkbox
            label="Read-only"
            bind:checked={readOnly}
            disabled={pending}
          />
          <Button type="submit" size="sm" disabled={pending}>Create</Button>
        </form>
      {:else}
        <button
          type="button"
          class="add-row"
          disabled={pending || !!issuedToken}
          onclick={() => (creating = true)}
          ><PlusIcon size={14} aria-hidden="true" />New token</button
        >
      {/if}
    {/if}
    {#if issuedToken}
      <Notice variant="inline" icon={infoIcon}>
        <div>Copy this token now. Kata won't show it again.</div>
        <div class="token-secret">
          <CopyCommand command={issuedToken} ariaLabel="Copy token" />
          <Button size="sm" onclick={onDismissIssued}>Done</Button>
        </div>
      </Notice>
    {/if}

    {#if error}
      <Notice variant="inline" live tone="error" icon={errorIcon} message={error} />
    {:else if loading && tokens.length === 0}
      <p class="audit-message" role="status">Loading credentials…</p>
    {:else if tokens.length === 0}
      <p class="audit-message" role="status">No tokens yet.</p>
    {:else if visibleTokens.length === 0}
      <p class="audit-message" role="status">No matching credentials</p>
    {:else}
      {#if loading}
        <p class="audit-message" role="status">Refreshing credentials…</p>
      {/if}
      <ul class="credential-list" aria-label="Credentials">
        {#each visibleTokens as token (token.id)}
          <li class="credential">
            <div class="credential-line">
              <strong class="credential-name" class:unnamed={!token.name}
                >{token.name ?? 'Unnamed'}</strong
              >
              <span class="credential-actor">
                <Avatar name={token.actor} decorative size={16} />
                <span>{token.actor}</span>
              </span>
              {#if token.access === 'read'}
                <Chip size="xs" uppercase={false}>Read-only</Chip>
              {/if}
              {#if token.state !== 'live'}
                <Chip size="xs" tone="danger" uppercase={false}
                  >{token.state === 'expired' ? 'Expired' : 'Revoked'}</Chip
                >
              {/if}
              <span class="credential-id">ID {token.id}</span>
              {#if onMutation && token.state === 'live'}
                <button
                  type="button"
                  class="text-action"
                  aria-label={`Revoke ${token.name || token.actor}`}
                  disabled={pending}
                  onclick={() => void revoke(token)}>Revoke…</button
                >
              {/if}
            </div>
            <div class="credential-meta">
              <span
                >Created <time datetime={token.created_at} title={exact(token.created_at)}
                  >{ago(token.created_at)}</time
                ></span
              >
              {#if token.last_used_at}
                <span
                  >Last used <time datetime={token.last_used_at} title={exact(token.last_used_at)}
                    >{ago(token.last_used_at)}</time
                  ></span
                >
              {:else}
                <span>Never used</span>
              {/if}
              {#if token.expires_at}
                <span
                  >{token.state === 'expired' ? 'Expired' : 'Expires'}
                  <time datetime={token.expires_at} title={exact(token.expires_at)}
                    >{formatDay(token.expires_at)}</time
                  ></span
                >
              {/if}
              {#if token.revoked_at}
                <span
                  >Revoked <time datetime={token.revoked_at} title={exact(token.revoked_at)}
                    >{ago(token.revoked_at)}</time
                  ></span
                >
              {/if}
            </div>
            {#if token.scope}
              <div class="credential-meta credential-scope">
                <span>Scoped to issue subtree</span>
                <span class="uid" title="Project">{token.scope.project_uid}</span>
                <span class="uid" title="Root issue">{token.scope.root_issue_uid}</span>
              </div>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}
  </SettingsSection>
</div>

<style>
  .credential-audit {
    min-width: 0;
  }

  .token-form {
    margin-top: var(--space-2);
  }

  .token-secret {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    margin-top: var(--space-3);
    padding-bottom: var(--space-2);
    min-width: 0;
  }

  .filters {
    display: grid;
    grid-template-columns: 1fr 1fr 1fr;
    gap: var(--space-4);
  }

  .filters :global(.kit-select-dropdown) {
    width: 100%;
  }

  .filters :global(.kit-search-input) {
    height: 26px;
  }

  .audit-message {
    margin: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }

  .credential-list {
    display: grid;
    gap: var(--space-5);
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .credential {
    display: grid;
    gap: var(--space-1);
    min-width: 0;
  }

  .credential-line,
  .credential-meta {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    column-gap: var(--space-3);
    row-gap: var(--space-1);
    min-width: 0;
  }

  .credential-line :global(.text-action) {
    margin-left: auto;
  }

  .credential-name {
    color: var(--text-primary);
    font-weight: var(--font-weight-semibold);
    overflow-wrap: anywhere;
  }

  .credential-name.unnamed {
    color: var(--text-secondary);
    font-weight: 400;
  }

  .credential-actor {
    display: inline-flex;
    align-items: center;
    gap: var(--space-2);
    min-width: 0;
    color: var(--text-secondary);
    overflow-wrap: anywhere;
  }

  .credential-meta {
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }

  /* Dots between the times, so the line reads "Created … · Last used …". */
  .credential-meta:not(.credential-scope) > span + span::before {
    margin-right: var(--space-3);
    content: '·';
  }

  .credential-id,
  .uid {
    color: var(--text-muted);
    font-family: var(--font-mono);
    font-size: var(--font-size-xs);
    overflow-wrap: anywhere;
  }

  @media (max-width: 760px) {
    .filters {
      grid-template-columns: 1fr 1fr;
    }

    .filters :global(.kit-search-input) {
      grid-column: 1 / -1;
    }
  }
</style>
