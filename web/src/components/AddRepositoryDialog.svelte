<script lang="ts">
  import CornerLeftUpIcon from '@lucide/svelte/icons/corner-left-up'
  import FolderIcon from '@lucide/svelte/icons/folder'
  import { Button, IconButton, TextInput, overlayScrollbars } from '@kenn-io/kit-ui'
  import { untrack } from 'svelte'
  import Modal from './Modal.svelte'
  import type { UIFoldersResponseBody } from '../lib/api/generated'
  import type { KataProjectSummary } from '../lib/kata/types'

  interface Props {
    open: boolean
    projects: readonly KataProjectSummary[]
    onListFolders: (path?: string) => Promise<UIFoldersResponseBody>
    onLink: (path: string, name: string | undefined) => Promise<void>
    onClose: () => void
  }
  let { open, projects, onListFolders, onLink, onClose }: Props = $props()
  const controlID = $props.id()
  const projectListID = `${controlID}-projects`
  let nameInput: HTMLInputElement | undefined = $state()
  let listing = $state<UIFoldersResponseBody>()
  let path = $state('')
  let name = $state('')
  let chosen = $state(false)
  let loading = $state(false)
  let linking = $state(false)
  let readError = $state<string>()
  let linkError = $state<string>()
  let listFrame: HTMLDivElement | undefined = $state()
  let loadGeneration = 0
  let linkGeneration = 0
  let pathEditGeneration = 0
  const projectName = $derived(name.trim())

  $effect(() => {
    if (nameInput) nameInput.setAttribute('list', projectListID)
  })
  $effect(() => {
    if (!open) return
    untrack(() => {
      path = ''
      name = ''
      chosen = false
      linking = false
      listing = undefined
      void load()
    })
    return () => {
      loadGeneration++
      linkGeneration++
    }
  })
  const unquote = (value: string) => value.match(/^\s*"([^"]+)"\s*$/)?.[1] ?? value
  async function load(nextPath?: string): Promise<void> {
    if (nextPath !== undefined) {
      nextPath = unquote(nextPath)
      path = nextPath
      chosen = true
    }
    const requestedPath = path
    const editGeneration = pathEditGeneration
    const generation = ++loadGeneration
    loading = true
    readError = undefined
    linkError = undefined
    try {
      const next = await onListFolders(nextPath)
      if (generation === loadGeneration) {
        listing = next
        if (editGeneration === pathEditGeneration && path === requestedPath) path = next.path
      }
    } catch (err) {
      if (generation === loadGeneration)
        readError = err instanceof Error && err.message ? err.message : "Can't open this folder."
    } finally {
      if (generation === loadGeneration) loading = false
    }
  }
  async function link(): Promise<void> {
    if (!chosen || !path.trim() || linking) return
    path = unquote(path)
    linking = true
    const generation = ++linkGeneration
    linkError = undefined
    try {
      const homeRelative = path === '~' || path.startsWith('~/') || path.startsWith('~\\')
      const selectedPath = homeRelative ? (await onListFolders(path)).path : path
      if (generation !== linkGeneration) return
      await onLink(selectedPath, projectName || undefined)
    } catch (err) {
      if (generation === linkGeneration)
        linkError =
          err instanceof Error && err.message ? err.message : 'Could not link this repository.'
    } finally {
      if (generation === linkGeneration) linking = false
    }
  }
</script>

<Modal
  {open}
  title="Add repository"
  width={560}
  onClose={() => {
    if (!linking) onClose()
  }}
>
  <div class="repo-picker">
    <div class="repo-location">
      <IconButton
        ariaLabel="Up"
        disabled={!listing?.parent || linking}
        onclick={() => void load(listing?.parent)}><CornerLeftUpIcon size={14} /></IconButton
      >
      <TextInput
        bind:value={path}
        block
        ariaLabel="Folder path"
        disabled={linking}
        oninput={() => {
          pathEditGeneration++
          chosen = path.trim() !== ''
        }}
        onkeydown={(event) => {
          if (event.key === 'Enter') {
            event.preventDefault()
            if (path.trim()) void load(path)
          }
        }}
      />
    </div>
    <div class="repo-folders-frame" bind:this={listFrame}>
      {#if readError}
        <div class="repo-empty repo-read-error">
          <p class="repo-error" role="alert">{readError}</p>
          <Button
            size="sm"
            label="Retry"
            disabled={linking}
            onclick={() => void load(path.trim() ? path : undefined)}
          />
        </div>
      {:else}
        <div class="repo-folders" {@attach overlayScrollbars({ axis: 'y', host: listFrame })}>
          <ul aria-label="Folders" aria-busy={loading}>
            {#each listing?.folders ?? [] as folder (folder.path)}
              <li>
                <button type="button" disabled={linking} onclick={() => void load(folder.path)}
                  ><FolderIcon size={16} /><span>{folder.name}</span></button
                >
              </li>
            {:else}
              {#if listing && !loading}<li class="repo-empty">No folders here.</li>{/if}
            {/each}
          </ul>
        </div>
      {/if}
    </div>
    <div class="repo-project">
      <TextInput
        bind:value={name}
        bind:inputEl={nameInput}
        block
        ariaLabel="Project"
        placeholder="Project name"
        disabled={linking}
        onkeydown={(event) => {
          if (event.key === 'Enter') {
            event.preventDefault()
            void link()
          }
        }}
      />
      <datalist id={projectListID}
        >{#each projects as project (project.uid)}<option value={project.name}
          ></option>{/each}</datalist
      >
      <p class="repo-help">Optional when Kata can infer a project name.</p>
    </div>
    {#if linkError}<p class="repo-error" role="alert">{linkError}</p>{/if}
  </div>
  {#snippet footer()}
    <Button size="sm" label="Cancel" disabled={linking} onclick={() => onClose()} />
    <Button
      size="sm"
      tone="info"
      surface="solid"
      label="Link"
      disabled={(!chosen || !path.trim()) && !linking}
      busy={linking}
      onclick={() => void link()}
    />
  {/snippet}
</Modal>

<style>
  .repo-picker {
    display: grid;
    gap: var(--space-4);
    min-width: 0;
  }
  .repo-location {
    display: grid;
    grid-template-columns: auto minmax(0, 1fr);
    align-items: center;
    gap: var(--space-3);
    min-width: 0;
  }
  .repo-folders-frame {
    min-width: 0;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
  }
  .repo-folders {
    height: min(320px, 45vh);
    overflow-y: auto;
    padding: var(--space-2);
  }
  .repo-folders ul {
    display: grid;
    margin: 0;
    padding: 0;
    list-style: none;
    transition: opacity 120ms ease-out;
  }
  .repo-folders ul[aria-busy='true'] {
    opacity: 0.55;
  }
  .repo-folders button {
    display: grid;
    grid-template-columns: 16px minmax(0, 1fr);
    align-items: center;
    gap: var(--space-3);
    width: 100%;
    min-height: var(--nav-subitem-h);
    padding: 0 9px;
    border-radius: 5px;
    color: var(--text-secondary);
    text-align: left;
  }
  .repo-folders button:hover:not(:disabled) {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }
  .repo-folders button:disabled {
    opacity: var(--opacity-disabled);
  }
  .repo-folders button span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .repo-empty {
    padding: var(--space-5) var(--space-4);
    color: var(--text-muted);
    font-size: var(--font-size-sm);
    text-align: center;
  }
  /* Matches the space above the message's letters below Retry. */
  .repo-read-error {
    display: grid;
    justify-items: center;
    gap: var(--space-3);
    padding-block-end: var(--space-6);
  }
  @media (max-width: 640px), (pointer: coarse) {
    .repo-read-error :global(.kit-button) {
      min-height: 44px;
    }
  }
  .repo-project {
    display: grid;
    gap: var(--space-2);
  }
  .repo-help {
    margin: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }
  .repo-error {
    margin: 0;
    font-size: var(--font-size-sm);
    color: var(--accent-red);
    overflow-wrap: anywhere;
  }
</style>
