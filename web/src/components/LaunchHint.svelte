<script lang="ts">
  import { Button } from '@kenn-io/kit-ui'
  import StatusPage from './shared/StatusPage.svelte'

  interface Props {
    canSignIn: boolean
    onSignIn: () => Promise<boolean>
  }

  let { canSignIn, onSignIn }: Props = $props()
  let busy = $state(false)
  let failed = $state(false)

  async function signIn(): Promise<void> {
    if (busy) return
    busy = true
    failed = false
    try {
      failed = !(await onSignIn())
    } finally {
      busy = false
    }
  }
</script>

<StatusPage
  title="Sign in to Kata"
  description={canSignIn ? undefined : 'Open this page on the computer running Kata.'}
>
  {#if canSignIn}
    <Button tone="info" surface="solid" label="Sign in" {busy} onclick={signIn} />
    <p role="alert">{failed ? "Couldn't sign in. Try again." : ''}</p>
  {/if}
</StatusPage>

<style>
  [role='alert'] {
    color: var(--accent-red);
    font-size: var(--font-size-sm);
    margin: 0;
    min-block-size: 1lh;
  }
</style>
