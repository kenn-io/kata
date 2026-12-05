<script lang="ts">
  import { Button, copyToClipboard } from '@kenn-io/kit-ui'

  const prompt =
    'Help me set up Kata on this machine. Read https://katatracker.com/llms.txt. ' +
    'Run `kata doctor` and fix any problems it reports. ' +
    'In my current Git repository, run `kata init`, then run `kata agent setup` ' +
    "so coding agents load Kata's instructions in each session. " +
    'Read the output of `kata quickstart`, then explain how I track tasks here with Kata.'

  const docs = [
    { label: 'Quickstart', href: 'https://katatracker.com/docs/get-started/quickstart/' },
    { label: 'Agent workflows', href: 'https://katatracker.com/docs/workflows/agents/' },
    { label: 'MCP reference', href: 'https://katatracker.com/docs/reference/mcp/' },
  ]

  let copied = $state(false)
  let resetTimer: ReturnType<typeof setTimeout> | undefined

  async function copyPrompt(): Promise<void> {
    if (!(await copyToClipboard(prompt))) return
    copied = true
    clearTimeout(resetTimer)
    resetTimer = setTimeout(() => {
      copied = false
    }, 1500)
  }
</script>

<section class="agent-setup" aria-labelledby="agent-setup-title">
  <div class="agent-setup-head">
    <h3 id="agent-setup-title">Ask your coding agent to set up Kata</h3>
    <Button size="sm" label={copied ? 'Copied' : 'Copy prompt'} onclick={() => void copyPrompt()} />
  </div>
  <p class="agent-setup-prompt">{prompt}</p>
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
    padding: 8px 10px;
    border-radius: var(--radius-sm);
    background: var(--bg-inset);
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    line-height: 1.5;
    overflow-wrap: anywhere;
    user-select: all;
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
