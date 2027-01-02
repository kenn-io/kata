<script lang="ts">
  import AlarmClockIcon from '@lucide/svelte/icons/alarm-clock'
  import BellRingIcon from '@lucide/svelte/icons/bell-ring'
  import BookCheckIcon from '@lucide/svelte/icons/book-check'
  import CalendarClockIcon from '@lucide/svelte/icons/calendar-clock'
  import FolderGit2Icon from '@lucide/svelte/icons/folder-git-2'
  import InboxIcon from '@lucide/svelte/icons/inbox'
  import ListTodoIcon from '@lucide/svelte/icons/list-todo'
  import PlusIcon from '@lucide/svelte/icons/plus'
  import SettingsIcon from '@lucide/svelte/icons/settings'
  import UsersIcon from '@lucide/svelte/icons/users'
  import { isComposingKey, ScrollBox, showFlash, TextInput, Tooltip } from '@kenn-io/kit-ui'
  import { tick } from 'svelte'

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
    partial?: boolean
    areas: KataAreaSummary[]
    currentView: KataCurrentView
    searchFilters: KataTaskSearchFilters
    /** Why project creation is blocked; undefined when it is allowed. */
    projectCreationBlockedReason: string | undefined
    creatingProject?: boolean
    /** The unsent project name, shared so it outlives the navigation drawer. */
    createDraft?: string
    draftFenceGeneration?: number | undefined
    settingsActive?: boolean | undefined
    cronActive?: boolean | undefined
    header?: Snippet | undefined
    onOpenView: (name: KataTaskViewName) => void | Promise<void>
    onOpenProject: (projectUID: string) => void | Promise<void>
    onCreateProject: (name: string) => Promise<KataTaskMutationResponse>
    onOpenSettings?: (() => void | Promise<void>) | undefined
    /** Opens the Cron page; the entry is hidden when undefined. */
    onOpenCron?: (() => void) | undefined
    /** Opens Add repository; the row is hidden when undefined. */
    onAddRepository?: (() => void) | undefined
  }

  let {
    partial = false,
    areas,
    currentView,
    searchFilters,
    projectCreationBlockedReason,
    creatingProject = $bindable(false),
    createDraft = $bindable(''),
    draftFenceGeneration = 0,
    settingsActive = false,
    cronActive = false,
    header,
    onOpenView,
    onOpenProject,
    onCreateProject,
    onOpenSettings = () => {},
    onOpenCron = undefined,
    onAddRepository = undefined,
  }: Props = $props()

  const controlID = $props.id()
  const createReasonID = `${controlID}-create-reason`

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
  })
  let createSaving = $state(false)
  let createInput = $state<HTMLInputElement>()
  let createProjectButtonEl = $state<HTMLButtonElement>()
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
    createDraft = ''
    cancelCreatingProject()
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
      !partial &&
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

  function cancelCreatingProject(): void {
    creatingProject = false
  }

  async function focusCreateProjectButton(): Promise<void> {
    await tick()
    createProjectButtonEl?.focus()
  }

  function closeEmptyCreateField(): void {
    // Switching windows also blurs the field, but leaves it the active element.
    if (!createDraft.trim() && document.activeElement !== createInput) cancelCreatingProject()
  }

  // A press on the field's border or "+" must not blur the input.
  function keepCreateInputFocused(event: MouseEvent): void {
    if (event.target === createInput) return
    event.preventDefault()
    createInput?.focus()
  }

  async function submitCreateProject(): Promise<void> {
    const name = createDraft.trim()
    if (!name || createSaving || projectCreationBlockedReason) return
    createSaving = true
    try {
      await onCreateProject(name)
      // The field stays read-only, not disabled, while saving, so it still has
      // focus here unless the user moved elsewhere.
      const stayed = document.activeElement === createInput
      createDraft = ''
      cancelCreatingProject()
      if (stayed) await focusCreateProjectButton()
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
    <span class="nav-icon"><PlusIcon size={16} /></span>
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
            !cronActive &&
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
      {#if onOpenCron}
        <button type="button" class:active={cronActive} onclick={() => onOpenCron()}>
          <span class="nav-icon"><CalendarClockIcon size={16} /></span>
          <span class="nav-label">Cron</span>
        </button>
      {/if}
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
        <!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
        <form
          class="project-create-form"
          onmousedown={keepCreateInputFocused}
          onfocusout={closeEmptyCreateField}
          onsubmit={(event) => {
            event.preventDefault()
            void submitCreateProject()
          }}
        >
          <TextInput
            bind:inputEl={createInput}
            bind:value={createDraft}
            block
            ariaLabel="New project name"
            placeholder="Project name"
            readonly={createSaving}
            disabled={!createSaving && projectCreationBlockedReason !== undefined}
            onkeydown={(event) => {
              if (isComposingKey(event)) return
              if (event.key === 'Enter') {
                event.preventDefault()
                void submitCreateProject()
              } else if (event.key === 'Escape' && !createSaving) {
                event.preventDefault()
                cancelCreatingProject()
                void focusCreateProjectButton()
              }
            }}
          >
            {#snippet prefix()}<PlusIcon size={16} aria-hidden="true" />{/snippet}
          </TextInput>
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

  /* The height of the row it replaces, with "+" and text in that row's columns. */
  .project-create-form :global(.kit-text-input) {
    height: var(--nav-item-h);
    gap: var(--space-4);
    padding: 0 calc(8px - var(--border-width));
    font-size: var(--font-size-md);
  }

  .project-create-form :global(.kit-text-input:has(input:read-only)) {
    opacity: var(--opacity-disabled);
  }
</style>
