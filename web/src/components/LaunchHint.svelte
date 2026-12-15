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
    host: "Kata refused this browser's sign-in. Use a browser on the computer running Kata.",
    unavailable: "This Kata server isn't set up for browser sign-in.",
  }
</script>

<StatusPage title="Sign in to Kata" description={descriptions[help]}>
  {#if help === 'retry'}
    <p role="alert">Couldn't sign in. Try again.</p>
  {/if}
  {#if help === 'unavailable'}
    <Button
      class="launch-sign-in"
      tone="info"
      surface="solid"
      label="Check again"
      onclick={() => window.location.reload()}
    />
  {:else}
    <Button class="launch-sign-in" tone="info" surface="solid" label="Sign in" onclick={onSignIn} />
  {/if}
</StatusPage>

<style>
  [role='alert'] {
    margin: 0;
    color: var(--accent-red);
    font-size: var(--font-size-sm);
  }

  /* Sets the daemon switcher below apart from the sign-in action. */
  :global(.launch-sign-in) {
    margin-bottom: var(--space-6);
  }

  @media (max-width: 640px), (pointer: coarse) {
    :global(.kit-button.launch-sign-in) {
      min-height: 44px;
    }
  }
</style>
