<script lang="ts">
  import { formatRelativeTime } from '@kenn-io/kit-ui/utils/time'

  // When a sync last succeeded, with the full date on hover.
  interface Props {
    at?: string | undefined
  }
  let { at }: Props = $props()
</script>

{#if at}
  <time datetime={at} title={new Date(at).toLocaleString()}>{formatRelativeTime(at)}</time>
{:else}
  Never
{/if}
