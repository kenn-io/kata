<script lang="ts">
  import { formatRelativeTime } from '@kenn-io/kit-ui/utils/time'
  import { onMount } from 'svelte'

  // When a sync last succeeded, with the full date on hover.
  interface Props {
    at?: string | undefined
  }
  let { at }: Props = $props()

  // A failing sync keeps returning the same time, so the clock redraws its age.
  let now = $state(Date.now())
  onMount(() => {
    const timer = setInterval(() => {
      now = Date.now()
    }, 1000)
    return () => clearInterval(timer)
  })
  const age = $derived.by(() => {
    void now
    return formatRelativeTime(at)
  })
</script>

{#if at}
  <time datetime={at} title={new Date(at).toLocaleString()}>{age}</time>
{:else}
  Never
{/if}
