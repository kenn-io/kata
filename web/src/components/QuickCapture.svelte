<script lang="ts">
  import { Button, isComposingKey, SelectDropdown } from '@kenn-io/kit-ui'
  import PlusIcon from '@lucide/svelte/icons/plus'

  import MatchingTasks, { type MatchingTask } from './MatchingTasks.svelte'
  import Modal from './Modal.svelte'

  interface Props {
    open: boolean
    inline?: boolean | undefined
    draft?: string | undefined
    /** The project the user picked, if any. */
    projectUID?: string | undefined
    mutationMessage?: string | undefined
    disabled?: boolean | undefined
    draftFenceGeneration?: number | undefined
    projects?: { uid: string; name: string }[] | undefined
    defaultProjectUID?: string | undefined
    onClose: () => void
    onSubmit: (title: string, projectUID?: string, forceNew?: boolean) => void | Promise<void>
    taskHref: (uid: string) => string
    onOpenIssue: (uid: string) => void
  }

  let {
    open,
    inline = false,
    draft: title = $bindable(''),
    projectUID: selectedProjectUID = $bindable(),
    mutationMessage = undefined,
    disabled = false,
    draftFenceGeneration = 0,
    projects = undefined,
    defaultProjectUID = undefined,
    onClose,
    onSubmit,
    taskHref,
    onOpenIssue,
  }: Props = $props()

  let input = $state<HTMLInputElement>()
  let pending = $state(false)
  let error = $state<string | null>(null)
  // Tasks the daemon matched to the refused draft; they apply only to that title and project.
  let matches = $state<{ title: string; project: string; tasks: MatchingTask[] } | undefined>(
    undefined,
  )
  let lastDraftFenceGeneration = $state<number | null>(null)
  // A picked project that's gone is never swapped for another.
  const effectiveProjectUID = $derived(
    projects?.some((project) => project.uid === (selectedProjectUID || defaultProjectUID))
      ? selectedProjectUID || defaultProjectUID
      : '',
  )
  const projectReady = $derived(!projects || !!effectiveProjectUID)

  $effect(() => {
    if (open && !disabled) input?.focus()
  })

  $effect(() => {
    // While the project list is refreshing (undefined), the project can't be compared.
    if (
      matches &&
      (title.trim() !== matches.title ||
        (projects && (effectiveProjectUID ?? '') !== matches.project))
    )
      matches = undefined
  })

  $effect(() => {
    // Unsent text stays, with its project, until it's added or discarded.
    if (!open) {
      pending = false
      error = null
      matches = undefined
      if (!title) selectedProjectUID = undefined
    }
  })

  $effect(() => {
    const nextGeneration = draftFenceGeneration
    if (lastDraftFenceGeneration === null) {
      lastDraftFenceGeneration = nextGeneration
      return
    }
    if (nextGeneration === lastDraftFenceGeneration) return
    lastDraftFenceGeneration = nextGeneration
    pending = false
  })

  async function submit(): Promise<void> {
    const value = title.trim()
    if (!value || pending || disabled || !projectReady) return
    // Add again, with the warning still showing for this title and project, creates it anyway.
    const projectUID = effectiveProjectUID ?? ''
    const forceNew = matches?.title === value && matches.project === projectUID
    pending = true
    error = null
    try {
      if (forceNew) await onSubmit(value, projects ? projectUID : undefined, true)
      else if (projects) await onSubmit(value, projectUID)
      else await onSubmit(value)
      title = ''
      onClose()
    } catch (err) {
      const tasks = (err as { candidates?: MatchingTask[] } | null)?.candidates
      if (tasks?.length) matches = { title: value, project: projectUID, tasks }
      else {
        // A failed forced Add keeps the warning, so the retry is one click.
        if (!forceNew) matches = undefined
        const message = err instanceof Error ? err.message : 'Could not create task.'
        if (!inline || message !== mutationMessage) error = message
      }
    } finally {
      pending = false
    }
  }

  function close(): void {
    if (!pending) onClose()
  }

  function discard(): void {
    title = ''
    onClose()
  }

  function handleKeydown(event: KeyboardEvent): void {
    if (event.key === 'Enter' && !isComposingKey(event) && !event.shiftKey) {
      event.preventDefault()
      void submit()
    }
  }
</script>

{#snippet form()}
  <form
    class:inline
    class="capture"
    onsubmit={(event) => {
      event.preventDefault()
      void submit()
    }}
  >
    <label
      >{#if !inline}Title{/if}
      {#if inline}<PlusIcon size={16} class="capture-plus" />{/if}
      <input
        bind:this={input}
        class="capture-input"
        type="text"
        aria-label="Quick capture"
        placeholder={inline ? 'Add a task…' : 'Task title'}
        bind:value={title}
        onkeydown={handleKeydown}
        disabled={pending || disabled}
      />
    </label>
    {#if error}
      <p class="capture-error" role="alert">{error}</p>
    {/if}
    {#if matches}
      <MatchingTasks tasks={matches.tasks} {taskHref} {onOpenIssue} />
    {/if}
    {#if projects}
      <div class="project-row">
        <span>Project</span>
        <SelectDropdown
          title="Project"
          value={effectiveProjectUID ?? ''}
          options={[
            { value: '', label: 'Choose a project', disabled: true },
            ...projects.map((project) => ({ value: project.uid, label: project.name })),
          ]}
          onchange={(uid) => (selectedProjectUID = uid)}
          disabled={pending || disabled}
        />
      </div>
    {/if}
  </form>
{/snippet}

{#if inline}
  {@render form()}
{:else}
  <Modal {open} title="New task" onClose={close} width={560}>
    {@render form()}
    {#snippet footer()}
      {#if title}
        <Button size="sm" label="Discard" onclick={discard} disabled={pending} />
      {/if}
      <Button size="sm" label="Cancel" onclick={close} disabled={pending} />
      <Button
        size="sm"
        tone="info"
        surface="solid"
        label="Add"
        onclick={() => void submit()}
        disabled={disabled || pending || title.trim().length === 0 || !projectReady}
      >
        <PlusIcon size={12} strokeWidth={2} />
      </Button>
    {/snippet}
  </Modal>
{/if}

<style>
  .capture {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }

  .capture.inline label {
    display: block;
    position: relative;
  }

  .capture.inline :global(.capture-plus) {
    position: absolute;
    left: 16px;
    top: 50%;
    transform: translateY(-50%);
    color: var(--text-secondary);
    pointer-events: none;
  }
  .capture.inline .capture-input {
    height: 44px;
    padding-left: 40px;
  }

  .capture-input {
    width: 100%;
    height: 36px;
    padding: 0 12px;
    border-radius: var(--radius-sm);
    border: 1px solid var(--border-default);
    background: var(--bg-primary);
    color: var(--text-primary);
    font: inherit;
    font-size: var(--font-size-md);
  }

  .capture-error {
    margin: 0;
    padding: 8px 10px;
    border-radius: var(--radius-sm);
    background: color-mix(in srgb, var(--accent-red) 12%, transparent);
    color: var(--accent-red);
    font-size: var(--font-size-sm);
  }

  .capture label,
  .project-row {
    display: grid;
    grid-template-columns: 96px 1fr;
    align-items: baseline;
  }

  @media (max-width: 640px) {
    .capture label,
    .project-row {
      grid-template-columns: 1fr;
      gap: 6px;
    }
  }

  .capture-input:focus {
    outline: none;
    border-color: var(--accent-blue);
    box-shadow: 0 0 0 3px color-mix(in srgb, var(--accent-blue) 16%, transparent);
  }
</style>
