<script lang="ts">
  import { Button } from '@kenn-io/kit-ui'
  import StatusPage from './shared/StatusPage.svelte'

  interface Props {
    help: 'retry' | 'host' | 'unavailable'
    onSignIn: () => void
  }

  let { help, onSignIn }: Props = $props()
  const descriptions = {
    retry: undefined,
    host: 'Open this page on the computer running Kata.',
    unavailable: "This Kata server isn't set up for browser sign-in.",
  }
</script>

<StatusPage title="Sign in to Kata" description={descriptions[help]}>
  {#if help === 'retry'}
    <Button tone="info" surface="solid" label="Sign in" onclick={onSignIn} />
    <p role="alert">Couldn't sign in. Try again.</p>
  {/if}
</StatusPage>

<style>
  [role='alert'] {
    margin: 0;
    color: var(--accent-red);
    font-size: var(--font-size-sm);
  }
</style>
