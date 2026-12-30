<script lang="ts">
  import { Button } from '@kenn-io/kit-ui'
  import { tick } from 'svelte'

  import Modal from './Modal.svelte'
  import RecurrenceEditor from './RecurrenceEditor.svelte'
  import type { RecurrenceEditorMode } from './recurrenceEditorMode'
  import type {
    KataCreateRecurrenceInput,
    KataPatchRecurrenceInput,
    KataRecurrence,
  } from '../lib/kata/types'

  interface Props {
    open: boolean
    mode: RecurrenceEditorMode
    actor: string
    disabled?: boolean | undefined
    onClose: () => void
    onCreate: (projectID: number, input: KataCreateRecurrenceInput) => Promise<void>
    onPatch: (
      recurrence: KataRecurrence,
      input: KataPatchRecurrenceInput,
      etag: string,
    ) => Promise<void>
  }

  let { open, mode, actor, disabled = false, onClose, onCreate, onPatch }: Props = $props()

  let busy = $state(false)
  let editorRef: {
    trySave: () => Promise<void>
    canSave: () => boolean
    hasChanges: () => boolean
  } | null = $state(null)
  let confirmingDiscard = $state(false)
  let editedField: HTMLElement | null = null
  let cancelSlot: HTMLElement | null = $state(null)

  // This form keeps no draft, so closing it asks first. Escape on the question returns to the form.
  function close(): void {
    if (busy) return
    if (confirmingDiscard) {
      confirmingDiscard = false
      // Cancel was replaced by the question, so focus its new button when it asked.
      void tick().then(() =>
        (editedField?.isConnected ? editedField : cancelSlot?.querySelector('button'))?.focus(),
      )
    } else if (editorRef?.hasChanges()) {
      editedField = document.activeElement as HTMLElement | null
      confirmingDiscard = true
    } else onClose()
  }

  async function handleSave() {
    if (disabled || !editorRef) return
    if (!editorRef.canSave()) return
    busy = true
    try {
      await editorRef.trySave()
    } finally {
      busy = false
    }
  }
</script>

<Modal
  {open}
  title={mode.kind === 'create' ? 'Repeat' : 'Edit recurrence'}
  onClose={close}
  width={560}
>
  <RecurrenceEditor bind:this={editorRef} {mode} {actor} {onCreate} {onPatch} onSaved={onClose} />
  {#snippet footer()}
    {#if confirmingDiscard}
      <span role="alert">Discard your changes?</span>
      <span {@attach (node: HTMLElement) => node.querySelector('button')?.focus()}>
        <Button size="sm" label="Keep editing" onclick={close} />
      </span>
      <Button size="sm" tone="danger" surface="solid" label="Discard" onclick={onClose} />
    {:else}
      <span bind:this={cancelSlot}>
        <Button size="sm" label="Cancel" disabled={busy} onclick={close} />
      </span>
      <Button
        size="sm"
        tone="info"
        surface="solid"
        label={busy ? 'Saving...' : 'Save'}
        disabled={disabled || busy || !editorRef?.canSave()}
        onclick={() => void handleSave()}
      />
    {/if}
  {/snippet}
</Modal>
