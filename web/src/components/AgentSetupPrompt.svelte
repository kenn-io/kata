<script lang="ts">
  import { onDestroy } from 'svelte'
  import { Button, copyToClipboard } from '@kenn-io/kit-ui'
  import CheckIcon from '@lucide/svelte/icons/check'
  import CopyIcon from '@lucide/svelte/icons/copy'

  const prompt =
    'Help me get started with Kata. Read https://katatracker.com/llms.txt, run `kata init` ' +
    "in this Git repository, and set up my coding agents to load Kata's instructions in every session."
  // Backticks mark commands: odd-numbered segments render as inline code.
  const segments = prompt.split('`')

  const docs = [
    { label: 'Quickstart', href: 'https://katatracker.com/docs/get-started/quickstart/' },
    { label: 'Agent workflows', href: 'https://katatracker.com/docs/workflows/agents/' },
    { label: 'MCP reference', href: 'https://katatracker.com/docs/reference/mcp/' },
  ]

  let copied = $state<boolean | undefined>(undefined)
  let resetTimer: ReturnType<typeof setTimeout> | undefined

  async function copyPrompt(): Promise<void> {
    copied = await copyToClipboard(prompt)
    clearTimeout(resetTimer)
    resetTimer = setTimeout(() => {
      copied = undefined
    }, 1500)
  }

  onDestroy(() => clearTimeout(resetTimer))
</script>

<section class="agent-setup" aria-labelledby="agent-setup-title">
  <div class="agent-setup-head">
    <h3 id="agent-setup-title">Set up with your coding agent</h3>
    <Button
      size="sm"
      label={copied === undefined ? 'Copy prompt' : copied ? 'Copied' : 'Copy failed'}
      onclick={() => void copyPrompt()}
    >
      {#if copied}
        <CheckIcon size={14} aria-hidden="true" />
      {:else}
        <CopyIcon size={14} aria-hidden="true" />
      {/if}
    </Button>
    <span class="kit-sr-only" role="status"
      >{copied === undefined ? '' : copied ? 'Prompt copied' : 'Could not copy the prompt'}</span
    >
  </div>
  <p class="agent-setup-prompt">
    {#each segments as segment, index (index)}{#if index % 2 === 1}<code>{segment}</code
        >{:else}{segment}{/if}{/each}
  </p>
</section>
<nav class="setup-docs" aria-label="Kata documentation">
  <span>Docs</span>
  {#each docs as doc (doc.href)}
    <a href={doc.href} target="_blank" rel="noopener noreferrer">{doc.label}</a>
  {/each}
</nav>

<style>
  .agent-setup {
    width: 100%;
    box-sizing: border-box;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    padding: 12px 16px;
    text-align: left;
  }
  .agent-setup-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    flex-wrap: wrap;
    gap: 8px;
  }
  h3 {
    margin: 0;
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    font-weight: var(--font-weight-semibold, 600);
  }
  .agent-setup-prompt {
    margin: 8px 0 0;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    line-height: 1.5;
    overflow-wrap: anywhere;
  }
  .agent-setup-prompt code {
    padding: 1px 4px;
    border-radius: var(--radius-sm);
    background: var(--bg-inset);
    color: var(--text-primary);
    font-size: 0.95em;
  }
  .setup-docs {
    display: flex;
    flex-wrap: wrap;
    gap: 4px 16px;
    margin-top: 4px;
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .setup-docs a {
    color: var(--text-secondary);
    text-decoration: underline;
    text-underline-offset: 2px;
  }
  .setup-docs a:hover {
    color: var(--text-primary);
  }
</style>
