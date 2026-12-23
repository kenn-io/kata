<script lang="ts">
  import AlarmClockIcon from '@lucide/svelte/icons/alarm-clock'
  import BellRingIcon from '@lucide/svelte/icons/bell-ring'
  import BookCheckIcon from '@lucide/svelte/icons/book-check'
  import FolderGit2Icon from '@lucide/svelte/icons/folder-git-2'
  import InboxIcon from '@lucide/svelte/icons/inbox'
  import ListTodoIcon from '@lucide/svelte/icons/list-todo'
  import PlusIcon from '@lucide/svelte/icons/plus'
  import SettingsIcon from '@lucide/svelte/icons/settings'
  import UsersIcon from '@lucide/svelte/icons/users'
  import { ScrollBox, showFlash, Tooltip } from '@kenn-io/kit-ui'

  import GroupedSidebarSection from './GroupedSidebarSection.svelte'
  import { markColor } from '../lib/marks'

  import type {
    KataTaskMutationResponse,
    KataTaskSearchFilters,
    KataTaskViewName,
  } from '../lib/kata/types'
  import type { KataAreaSummary, KataCurrentView } from '../lib/kata/authority'
  import type { Snippet } from 'svelte'

  interface Props {
    areas: KataAreaSummary[]
    currentView: KataCurrentView
    searchFilters: KataTaskSearchFilters
    /** Why project creation is blocked; undefined when it is allowed. */
    projectCreationBlockedReason: string | undefined
    creatingProject?: boolean
    draftFenceGeneration?: number | undefined
    settingsActive?: boolean | undefined
    header?: Snippet | undefined
    onOpenView: (name: KataTaskViewName) => void | Promise<void>
    onOpenProject: (projectUID: string) => void | Promise<void>
    onCreateProject: (name: string) => Promise<KataTaskMutationResponse>
    onOpenSettings?: (() => void | Promise<void>) | undefined
    /** Opens Add repository; the row is hidden when undefined. */
    onAddRepository?: (() => void) | undefined
  }

  let {
    areas,
    currentView,
    searchFilters,
    projectCreationBlockedReason,
    creatingProject = $bindable(false),
    draftFenceGeneration = 0,
    settingsActive = false,
    header,
    onOpenView,
    onOpenProject,
    onCreateProject,
    onOpenSettings = () => {},
    onAddRepository = undefined,
  }: Props = $props()

  const controlID = $props.id()
  const createReasonID = `${controlID}-create-reason`
  const createEmptyHintID = `${controlID}-create-empty-hint`
  const createEmptyHint = 'Enter a project name first.'

  const systemViews: Array<{
    name: KataTaskViewName
    label: string
    icon: typeof InboxIcon
  }> = [
    { name: 'inbox', label: 'Inbox', icon: InboxIcon },
    { name: 'attention', label: 'Needs attention', icon: BellRingIcon },
    { name: 'scheduled', label: 'Scheduled', icon: AlarmClockIcon },
    { name: 'delegated', label: 'Delegated', icon: UsersIcon },
    { name: 'all', label: 'All open', icon: ListTodoIcon },
    { name: 'logbook', label: 'Logbook', icon: BookCheckIcon },
  ]

  $effect(() => {
    if (creatingProject) queueMicrotask(() => createInput?.focus())
    else createDraft = ''
  })
  let createDraft = $state('')
  let createSaving = $state(false)
  let createInput: HTMLInputElement | null = $state(null)
  let createProjectButtonEl: HTMLButtonElement | null = $state(null)
  let collapsedAreas = $state<string[]>([])
  let lastDraftFenceGeneration = $state<number | null>(null)
  $effect(() => {
    const nextGeneration = draftFenceGeneration
    if (lastDraftFenceGeneration === null) {
      lastDraftFenceGeneration = nextGeneration
      return
    }
    if (nextGeneration === lastDraftFenceGeneration) return
    lastDraftFenceGeneration = nextGeneration
    cancelCreatingProject(false)
  })

  function toggleArea(name: string): void {
    collapsedAreas = collapsedAreas.includes(name)
      ? collapsedAreas.filter((area) => area !== name)
      : [...collapsedAreas, name]
  }

  // Counts come from the list the user is looking at, so a badge never
  // disagrees with the rows beneath it (Inbox holds future start dates back).
  function viewCount(name: KataTaskViewName): number | undefined {
    if (
      (name === 'inbox' || name === 'attention') &&
      currentView.name === name &&
      searchFilters.scope.kind === 'all'
    ) {
      return currentView.groups.reduce((sum, group) => sum + group.issues.length, 0)
    }
    return undefined
  }

  // A system view stays highlighted while narrowed to a project; a project row
  // is highlighted only while browsing that project on its own.
  function isProjectActive(uid: string): boolean {
    return (
      currentView.name === 'all' &&
      searchFilters.scope.kind === 'project' &&
      searchFilters.scope.project_uid === uid
    )
  }

  function startCreatingProject(): void {
    if (projectCreationBlockedReason) return
    creatingProject = true
  }

  function cancelCreatingProject(restoreFocus: boolean | 'auto' = 'auto'): void {
    creatingProject = false
    const shouldRestore =
      restoreFocus === true ||
      (restoreFocus === 'auto' &&
        (document.activeElement === document.body ||
          document.activeElement === document.documentElement))
    if (shouldRestore) {
      queueMicrotask(() => createProjectButtonEl?.focus())
    }
  }

  function handleCreateFieldFocusOut(event: FocusEvent): void {
    const field = event.currentTarget
    if (!(field instanceof HTMLElement)) return
    const next = event.relatedTarget
    if (next instanceof Node && field.contains(next)) return
    // AppShell keeps a hidden desktop sidebar mounted beside the mobile drawer.
    if (next instanceof Element && next.closest('.project-create-field')) return
    queueMicrotask(() => {
      if (field.contains(document.activeElement)) return
      if (!createDraft.trim()) cancelCreatingProject('auto')
    })
  }

  function createNameDraft(): string {
    return createDraft.trim()
  }

  function requestCreateProject(): void {
    if (!createNameDraft() || createSaving || projectCreationBlockedReason) return
    void submitCreateProject()
  }

  async function submitCreateProject(): Promise<void> {
    const name = createNameDraft()
    if (!name || createSaving || projectCreationBlockedReason) return
    createSaving = true
    try {
      await onCreateProject(name)
      cancelCreatingProject(true)
    } catch (err) {
      showFlash(err instanceof Error ? err.message : 'Could not create project.', {
        tone: 'danger',
      })
    } finally {
      createSaving = false
    }
  }
</script>

{#snippet createProjectButton()}
  <!-- aria-disabled keeps the blocked button focusable so keyboard users reach its reason. -->
  <button
    bind:this={createProjectButtonEl}
    type="button"
    class="project-create-button"
    aria-disabled={projectCreationBlockedReason ? 'true' : undefined}
    aria-describedby={projectCreationBlockedReason ? createReasonID : undefined}
    onclick={startCreatingProject}
  >
    <span class="nav-icon"><PlusIcon size={16} aria-hidden="true" /></span>
    <span>New project</span>
  </button>
{/snippet}

{#snippet addRepositoryButton(open: () => void)}
  <button
    type="button"
    class="project-create-button"
    aria-disabled={projectCreationBlockedReason ? 'true' : undefined}
    aria-describedby={projectCreationBlockedReason ? createReasonID : undefined}
    onclick={() => {
      if (!projectCreationBlockedReason) open()
    }}
  >
    <span class="nav-icon"><FolderGit2Icon size={16} /></span>
    <span>Add repository</span>
  </button>
{/snippet}

<div class="kata-sidebar" aria-label="Kata navigation">
  {#if header}<div class="sidebar-header">{@render header()}</div>{/if}
  <ScrollBox label="Kata navigation">
    <nav class="kata-nav" aria-label="System views">
      {#each systemViews as view (view.name)}
        {@const Icon = view.icon}
        {@const count = viewCount(view.name)}
        <button
          type="button"
          class:group-start={view.name === 'all'}
          class:active={!settingsActive &&
            currentView.name === view.name &&
            (view.name !== 'all' || searchFilters.scope.kind === 'all')}
          aria-label={count !== undefined ? `${view.label} ${count}` : view.label}
          onclick={() => {
            void onOpenView(view.name)
          }}
        >
          <span class="nav-icon"><Icon size={16} /></span>
          <span class="nav-label">{view.label}</span>
          {#if count !== undefined}
            <span class="nav-count">{count}</span>
          {/if}
        </button>
      {/each}
    </nav>

    {#each areas as area (area.name)}
      <GroupedSidebarSection
        label={area.name}
        count={area.projects.length}
        collapsed={collapsedAreas.includes(area.name)}
        onclick={() => toggleArea(area.name)}
      >
        {#each area.projects as project (project.uid)}
          <button
            type="button"
            class="project-select-button"
            class:active={isProjectActive(project.uid)}
            onclick={() => void onOpenProject(project.uid)}
          >
            <span class="project-mark" style:background={markColor(project.name)}></span>
            <span class="project-name">{project.name}</span>
            <span class="project-count count">{project.open_count}</span>
          </button>
        {/each}
      </GroupedSidebarSection>
    {/each}

    <div class="project-create">
      {#if creatingProject}
        <form
          class="project-create-form"
          onsubmit={(event) => {
            event.preventDefault()
            requestCreateProject()
          }}
        >
          <div class="project-create-field" onfocusout={handleCreateFieldFocusOut}>
            <input
              bind:this={createInput}
              class="project-create-input"
              aria-label="New project name"
              placeholder="Project name"
              bind:value={createDraft}
              onkeydown={(event) => {
                if (event.key === 'Enter') {
                  event.preventDefault()
                  requestCreateProject()
                } else if (event.key === 'Escape') {
                  event.preventDefault()
                  cancelCreatingProject(true)
                }
              }}
              disabled={createSaving || projectCreationBlockedReason !== undefined}
            />
            <button
              type="submit"
              class="project-create-leading"
              aria-label="Create new project"
              aria-disabled={!createNameDraft() ? 'true' : undefined}
              aria-describedby={!createNameDraft() ? createEmptyHintID : undefined}
              disabled={createSaving || projectCreationBlockedReason !== undefined}
              onclick={(event) => {
                if (!createNameDraft()) event.preventDefault()
              }}
              onkeydown={(event) => {
                if (event.key === 'Escape') {
                  event.preventDefault()
                  cancelCreatingProject(true)
                }
              }}
            >
              <span class="nav-icon"><PlusIcon size={16} aria-hidden="true" /></span>
            </button>
            <span id={createEmptyHintID} class="kit-sr-only">{createEmptyHint}</span>
          </div>
        </form>
      {:else if projectCreationBlockedReason}
        <Tooltip text={projectCreationBlockedReason}>
          {@render createProjectButton()}
        </Tooltip>
      {:else}
        {@render createProjectButton()}
      {/if}
      {#if onAddRepository && projectCreationBlockedReason}
        <Tooltip text={projectCreationBlockedReason}>
          {@render addRepositoryButton(onAddRepository)}
        </Tooltip>
      {:else if onAddRepository}
        {@render addRepositoryButton(onAddRepository)}
      {/if}
      {#if projectCreationBlockedReason}
        <span id={createReasonID} class="kit-sr-only">{projectCreationBlockedReason}</span>
      {/if}
    </div>
  </ScrollBox>
  <nav class="kata-nav sidebar-footer" aria-label="Settings">
    <button type="button" class:active={settingsActive} onclick={() => void onOpenSettings()}>
      <span class="nav-icon"><SettingsIcon size={16} /></span>
      <span class="nav-label">Settings</span>
    </button>
  </nav>
</div>

<style>
  .kata-sidebar {
    display: flex;
    flex: 1 1 auto;
    flex-direction: column;
    min-width: 0;
    min-height: 0;
    background: var(--bg-primary);
  }

  .kata-nav {
    display: grid;
    gap: var(--space-1);
    padding: var(--space-2) 8px var(--space-2);
  }

  /* All open and Logbook start a second group of views. */
  .kata-nav button.group-start {
    margin-top: calc(var(--space-4) - var(--space-1));
  }

  .sidebar-header {
    height: var(--layout-header-h);
    flex: none;
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto;
    align-items: center;
    padding: 0 8px 0 16px;
  }

  .sidebar-footer {
    margin-top: auto;
    padding-bottom: var(--space-4);
  }

  .kata-nav button,
  .project-select-button,
  .project-create-button {
    width: 100%;
    min-height: var(--nav-item-h);
    border: 0;
    border-radius: var(--radius-md);
    background: transparent;
    color: var(--text-secondary);
    display: grid;
    grid-template-columns: 16px minmax(0, 1fr) auto;
    align-items: center;
    gap: var(--space-4);
    padding: 0 8px;
    text-align: left;
    font: inherit;
    font-size: var(--font-size-md);
    cursor: pointer;
  }

  .kata-nav button:hover,
  .project-select-button:hover,
  .project-create-button:hover:not([aria-disabled='true']) {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }

  .project-create-button[aria-disabled='true'] {
    opacity: var(--opacity-disabled);
    cursor: not-allowed;
  }

  /* Reserve the field border so swapping button ↔ input does not nudge the icon. */
  .project-create-button {
    box-sizing: border-box;
    border: var(--border-width, 1px) solid transparent;
  }

  .kata-nav button.active,
  .project-select-button.active {
    background: var(--selected-list-bg, var(--bg-inset));
    color: var(--text-primary);
  }

  .nav-icon {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    color: var(--text-muted);
  }

  .project-select-button.active .project-count,
  .kata-nav button.active .nav-count {
    color: var(--text-primary);
  }

  .kata-nav button.active .nav-icon {
    color: var(--text-primary);
  }

  .nav-label,
  .project-name {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .nav-count,
  .project-count {
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    font-variant-numeric: tabular-nums;
  }

  .project-create {
    display: grid;
    gap: var(--space-1);
    padding: 0 8px 12px;
  }

  .project-select-button {
    min-height: var(--nav-subitem-h);
  }

  .project-mark {
    justify-self: center;
    width: 10px;
    height: 10px;
    border-radius: 3px;
  }

  .project-create-form {
    width: 100%;
  }

  .project-create-field {
    width: 100%;
    min-height: var(--nav-item-h);
    box-sizing: border-box;
    border: var(--border-width, 1px) solid var(--edge-control, var(--border-default));
    border-radius: var(--radius-md);
    background: transparent;
    color: var(--text-secondary);
    display: grid;
    grid-template-columns: 16px minmax(0, 1fr);
    align-items: center;
    gap: var(--space-4);
    padding: 0 8px;
  }

  .project-create-field:focus-within {
    position: relative;
    z-index: 1;
    border-color: var(--accent-blue);
    box-shadow: 0 0 0 2px color-mix(in srgb, var(--accent-blue) 18%, transparent);
  }

  /* Keyboard focus on + uses its own ring; don't double-outline the wrapper. */
  .project-create-field:focus-within:has(.project-create-leading:focus-visible) {
    border-color: var(--edge-control, var(--border-default));
    box-shadow: none;
  }

  .project-create-leading {
    grid-column: 1;
    grid-row: 1;
    justify-self: center;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    box-sizing: content-box;
    width: 16px;
    height: 16px;
    padding: 4px;
    margin: -4px;
    border: var(--border-width, 1px) solid transparent;
    border-radius: var(--radius-sm);
    background: transparent;
    color: inherit;
    cursor: pointer;
  }

  .project-create-leading:disabled,
  .project-create-leading[aria-disabled='true'] {
    opacity: var(--opacity-disabled);
    cursor: not-allowed;
  }

  .project-create-leading .nav-icon {
    color: var(--text-muted);
  }

  .project-create-leading:focus:not(:focus-visible) {
    outline: none;
    box-shadow: none;
  }

  .project-create-leading:focus-visible {
    outline: none;
    border-color: var(--accent-blue);
    box-shadow: 0 0 0 2px color-mix(in srgb, var(--accent-blue) 18%, transparent);
  }

  .project-create-input {
    grid-column: 2;
    grid-row: 1;
    width: 100%;
    min-width: 0;
    min-height: 0;
    border: 0;
    border-radius: 0;
    background: transparent;
    color: inherit;
    font: inherit;
    font-size: var(--font-size-md);
    padding: 0;
  }

  .project-create-input:focus {
    outline: none;
  }
</style>
