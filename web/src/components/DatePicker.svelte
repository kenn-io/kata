<script lang="ts">
  import { untrack } from 'svelte'
  import CalendarIcon from '@lucide/svelte/icons/calendar'
  import XIcon from '@lucide/svelte/icons/x'
  import {
    Button,
    Calendar,
    escapeLayer,
    IconButton,
    isComposingKey,
    todayStr,
  } from '@kenn-io/kit-ui'

  import { formatDay, validISODate } from '../lib/kata/dates'

  interface Props {
    value: string
    onchange: (value: string) => void
    ariaLabel?: string
    placeholder?: string
    disabled?: boolean
    clearable?: boolean
    clearLabel?: string
    initiallyOpen?: boolean
    /** The user left the calendar without picking: outside click, Escape, or the trigger. */
    onDismiss?: () => void
    class?: string
  }

  let {
    value,
    onchange,
    ariaLabel = 'Choose date',
    placeholder = 'Pick date',
    disabled = false,
    clearable = false,
    clearLabel,
    initiallyOpen = false,
    onDismiss,
    class: className = '',
  }: Props = $props()

  let open = $state(untrack(() => initiallyOpen))
  let rootEl = $state<HTMLDivElement>()
  let buttonEl = $state<HTMLButtonElement>()
  let calendarMonth = $derived(validISODate(value) ? value : todayStr())

  const popoverID = $props.id()
  const displayValue = $derived(value ? formatDay(value) : placeholder)
  const selectedDate = $derived(validISODate(value) ? value : '')

  $effect(() => {
    if (!open) return

    // A drag out of the calendar ends in a click outside it, so remember where
    // the press began.
    let pressedInside = false

    function handlePointerdown(event: PointerEvent): void {
      pressedInside = rootEl?.contains(event.target as Node) ?? false
    }

    function handleClick(event: MouseEvent): void {
      if (pressedInside || rootEl?.contains(event.target as Node)) return
      dismiss()
    }

    function handleKeydown(): void {
      pressedInside = false
    }

    // On the stack shared with drawers and dialogs, so Escape closes the
    // calendar before the surface around it, wherever focus is.
    const removeLayer = escapeLayer(() => {
      if (rootEl?.contains(document.activeElement)) buttonEl?.focus()
      dismiss()
    }, rootEl)

    // Capture the click, not the mousedown: dismissing can remove the row, which
    // would move the pressed control away before its click and undo its action.
    // Right and middle buttons send no click.
    const clickEvents = ['click', 'auxclick', 'contextmenu'] as const
    for (const type of clickEvents) document.addEventListener(type, handleClick, true)
    document.addEventListener('pointerdown', handlePointerdown, true)
    document.addEventListener('keydown', handleKeydown)
    return () => {
      removeLayer()
      for (const type of clickEvents) document.removeEventListener(type, handleClick, true)
      document.removeEventListener('pointerdown', handlePointerdown, true)
      document.removeEventListener('keydown', handleKeydown)
    }
  })

  function dismiss(): void {
    open = false
    onDismiss?.()
  }

  function pick(date: string): void {
    onchange(date)
    open = false
    buttonEl?.focus()
  }

  function clearDate(): void {
    onchange('')
    open = false
    buttonEl?.focus()
  }

  // An open calendar is an Escape layer. Closed, the picker can still be a row
  // to leave, such as after a failed save.
  function handleClosedKeydown(event: KeyboardEvent): void {
    if (event.key !== 'Escape' || isComposingKey(event)) return
    if (open || !onDismiss) return
    event.preventDefault()
    event.stopPropagation()
    buttonEl?.focus()
    dismiss()
  }
</script>

<div class={['date-picker', className]} bind:this={rootEl}>
  <span
    class="date-picker-trigger-host"
    {@attach (element: HTMLSpanElement) => {
      buttonEl = element.querySelector<HTMLButtonElement>('button') ?? undefined
      if (!buttonEl) return
      buttonEl.setAttribute('aria-haspopup', 'dialog')
      buttonEl.setAttribute('aria-controls', popoverID)
      buttonEl.onkeydown = handleClosedKeydown
    }}
  >
    <Button
      class="date-picker-trigger"
      size="sm"
      ariaLabel={`${ariaLabel}: ${displayValue}`}
      ariaExpanded={open}
      onclick={() => {
        if (disabled) return
        if (open) dismiss()
        else open = true
      }}
      {disabled}
    >
      <CalendarIcon size="13" strokeWidth="1.9" aria-hidden="true" />
      <span class="date-picker-value" class:placeholder={!value}>{displayValue}</span>
    </Button>
  </span>

  {#if clearable && value}
    <span
      class="date-picker-clear-host"
      {@attach (element: HTMLSpanElement) => {
        const clearButton = element.querySelector<HTMLButtonElement>('button')
        if (clearButton) clearButton.onkeydown = handleClosedKeydown
      }}
    >
      <IconButton
        class="date-picker-clear"
        size="sm"
        tone="danger"
        ariaLabel={clearLabel ?? `Clear ${ariaLabel.toLowerCase()}`}
        onclick={clearDate}
        {disabled}
      >
        <XIcon size="12" strokeWidth="2" aria-hidden="true" />
      </IconButton>
    </span>
  {/if}

  {#if open}
    <div
      id={popoverID}
      class="date-picker-popover kit-popover-card"
      role="dialog"
      aria-label={ariaLabel}
      tabindex="-1"
    >
      <Calendar
        bind:month={calendarMonth}
        selected={selectedDate ? { from: selectedDate, to: selectedDate } : null}
        onpick={pick}
      />
    </div>
  {/if}
</div>

<style>
  .date-picker {
    position: relative;
    display: inline-flex;
    align-items: center;
    gap: 2px;
    min-width: 136px;
  }

  .date-picker-trigger-host {
    display: inline-flex;
    flex: 1 1 auto;
    min-width: 0;
  }

  :global(.date-picker-trigger.kit-button) {
    justify-content: flex-start;
    width: 100%;
    height: 26px;
    min-height: 26px;
    padding: 0 8px;
    border-color: var(--border-muted);
    border-radius: var(--radius-sm);
    font-size: var(--font-size-xs);
    font-weight: 600;
  }

  :global(.date-picker-trigger.kit-button:hover:not(:disabled)),
  :global(.date-picker-trigger.kit-button[aria-expanded='true']) {
    border-color: var(--border-default);
    color: var(--text-primary);
  }

  .date-picker-value {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    text-align: left;
  }

  .placeholder {
    color: var(--text-muted);
  }

  .date-picker-clear-host {
    display: inline-flex;
    flex: 0 0 auto;
  }

  :global(.date-picker-clear.kit-icon-button) {
    width: 22px;
    height: 26px;
    border: 1px solid var(--border-muted);
    background: var(--bg-inset);
  }

  .date-picker-popover {
    position: absolute;
    z-index: 94;
    top: calc(100% + 3px);
    left: 0;
    width: max-content;
    padding: var(--space-3);
  }
</style>
