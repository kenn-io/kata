<script lang="ts">
  import { Notice } from '@kenn-io/kit-ui'
  import InfoIcon from '@lucide/svelte/icons/info'
  import { onMount } from 'svelte'

  interface Props {
    fetch: typeof globalThis.fetch
    onReport: (event: 'beta_notice_shown' | 'beta_notice_clicked') => void
  }
  let { fetch, onReport }: Props = $props()

  let notice = $state<{ text: string; url: string }>()

  async function claim() {
    try {
      // The daemon answers with the notice once per install, then with nothing.
      const response = await fetch('/api/v1/ui/promo', { method: 'POST' })
      if (response.status !== 200) return
      notice = (await response.json()) as { text: string; url: string }
      onReport('beta_notice_shown')
    } catch {
      // The notice is optional.
    }
  }

  onMount(() => {
    // A background tab must not use up the notice before anyone sees it.
    const claimWhenVisible = () => {
      if (document.visibilityState === 'hidden') return
      document.removeEventListener('visibilitychange', claimWhenVisible)
      void claim()
    }
    document.addEventListener('visibilitychange', claimWhenVisible)
    claimWhenVisible()
    return () => document.removeEventListener('visibilitychange', claimWhenVisible)
  })
</script>

{#if notice}
  <Notice
    class="promo-notice"
    variant="inline"
    live={false}
    actionLabel="Dismiss"
    onaction={() => (notice = undefined)}
  >
    {#snippet icon()}<InfoIcon />{/snippet}
    {notice.text}
    <a
      href={notice.url}
      target="_blank"
      rel="noreferrer"
      onclick={() => onReport('beta_notice_clicked')}
      onauxclick={(event) => {
        // A middle click opens the link without a click event.
        if (event.button === 1) onReport('beta_notice_clicked')
      }}
    >
      {notice.url.replace(/\?[^#]*/, '')}
    </a>
  </Notice>
{/if}

<style>
  /* The strip spans the window, so its corners are square. */
  :global(.kit-notice.promo-notice) {
    flex-shrink: 0;
    border-radius: 0;
  }

  :global(.kit-notice.promo-notice a) {
    text-decoration: underline;
  }
</style>
