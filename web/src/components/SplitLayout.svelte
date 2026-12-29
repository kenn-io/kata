<script lang="ts">
  import { SplitResizeHandle, type SplitResizeEvent } from '@kenn-io/kit-ui'
  import type { Snippet } from 'svelte'

  type Orientation = 'vertical' | 'horizontal'
  type SnippetFunction = () => ReturnType<Snippet>

  interface Props {
    orientation: Orientation
    primarySize: number | null
    defaultShare?: number | undefined
    secondaryBeside?: boolean
    minPrimary?: number
    minSecondary?: number
    responsiveBreakpoint?: number
    ariaLabel: string
    onResize: (size: number) => void
    primary: SnippetFunction
    secondary?: SnippetFunction | undefined
  }

  let {
    orientation,
    primarySize,
    defaultShare,
    secondaryBeside = $bindable(false),
    minPrimary = 200,
    minSecondary = 200,
    responsiveBreakpoint = 0,
    ariaLabel,
    onResize,
    primary,
    secondary,
  }: Props = $props()

  let container = $state<HTMLDivElement | null>(null)
  let containerWidth = $state(0)
  let containerHeight = $state(0)
  let resizeStartSize = 0
  let resizeTotalSize = 0
  let dragSize = $state<number | null>(null)

  const effectiveOrientation = $derived(
    orientation === 'horizontal' &&
      responsiveBreakpoint > 0 &&
      containerWidth < responsiveBreakpoint
      ? 'vertical'
      : orientation,
  )
  $effect(() => {
    secondaryBeside = Boolean(secondary) && effectiveOrientation === 'horizontal'
    if (!secondary) dragSize = null
  })
  const totalSize = $derived(effectiveOrientation === 'vertical' ? containerHeight : containerWidth)

  function axisSize(rect: DOMRect): number {
    return effectiveOrientation === 'vertical' ? rect.height : rect.width
  }

  function measure(rect: DOMRect): void {
    containerWidth = rect.width
    containerHeight = rect.height
  }

  function clampSize(size: number, total: number): number {
    if (total <= 0) return Math.max(minPrimary, size)
    const maxPrimary = Math.max(minPrimary, total - minSecondary)
    return Math.max(minPrimary, Math.min(maxPrimary, size))
  }

  $effect(() => {
    if (!container) return
    measure(container.getBoundingClientRect())
    if (typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver((entries) => {
      const entry = entries[0]
      if (!entry) return
      measure(entry.target.getBoundingClientRect())
    })
    observer.observe(container)
    return () => observer.disconnect()
  })

  function startResize(): void {
    if (!container) return
    resizeStartSize = appliedSize
    resizeTotalSize = axisSize(container.getBoundingClientRect())
  }

  function sizeForEvent(event: SplitResizeEvent): number {
    const multiplier = event.event instanceof KeyboardEvent && event.event.shiftKey ? 4 : 1
    return clampSize(resizeStartSize + event.delta * multiplier, resizeTotalSize)
  }

  function finishResize(event: SplitResizeEvent): void {
    dragSize = null
    const size = sizeForEvent(event)
    if (size !== resizeStartSize) onResize(size)
  }

  const desiredSize = $derived(dragSize ?? primarySize ?? totalSize * (defaultShare ?? 0))
  const appliedSize = $derived(totalSize > 0 ? clampSize(desiredSize, totalSize) : desiredSize)
  const valueMax = $derived(
    totalSize > 0 ? Math.max(minPrimary, totalSize - minSecondary) : minPrimary,
  )
</script>

<div
  class={['kata-sash', `kata-sash--${effectiveOrientation}`]}
  data-orientation={effectiveOrientation}
  bind:this={container}
>
  <div
    class:single={!secondary}
    class="pane pane-primary"
    style:flex-basis={secondary ? `${Math.round(appliedSize)}px` : undefined}
  >
    {@render primary()}
  </div>
  {#if secondary}
    <SplitResizeHandle
      orientation={effectiveOrientation}
      {ariaLabel}
      ariaValueMin={minPrimary}
      ariaValueMax={Math.round(valueMax)}
      ariaValueNow={Math.round(appliedSize)}
      keyboardStep={16}
      onResizeStart={startResize}
      onResize={(event) => (dragSize = sizeForEvent(event))}
      onResizeEnd={finishResize}
    />
    <div class="pane pane-secondary">
      {@render secondary()}
    </div>
  {/if}
</div>

<style>
  .kata-sash {
    min-width: 0;
    min-height: 0;
    display: flex;
    flex: 1 1 auto;
    overflow: hidden;
  }

  .kata-sash--vertical {
    flex-direction: column;
  }

  .kata-sash--horizontal {
    flex-direction: row;
  }

  .pane {
    min-width: 0;
    min-height: 0;
    display: flex;
    overflow: hidden;
  }

  .pane-primary {
    flex: 0 0 auto;
  }

  .pane-secondary {
    flex: 1 1 auto;
  }

  .pane-primary.single {
    flex: 1 1 auto;
  }
</style>
