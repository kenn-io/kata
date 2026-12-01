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
    host: 'This Kata server only signs in browsers on its own computer.',
    unavailable: "This Kata server isn't set up for browser sign-in.",
  }
</script>

<StatusPage title="Sign in to Kata" description={descriptions[help]}>
  {#if help !== 'unavailable'}
    <Button tone="info" surface="solid" label="Sign in" onclick={onSignIn} />
  {/if}
  {#if help === 'retry'}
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
