<script module lang="ts">
  export interface MatchingTask {
    uid: string
    short_id: string
    title: string
  }
</script>

<script lang="ts">
  import TriangleAlertIcon from '@lucide/svelte/icons/triangle-alert'

  interface Props {
    tasks: MatchingTask[]
    taskHref: (uid: string) => string
    onOpenIssue: (uid: string) => void
  }

  let { tasks, taskHref, onOpenIssue }: Props = $props()

  const matchesLabel = (count: number): string =>
    `Matches ${count} existing ${count === 1 ? 'task' : 'tasks'}`

  // A plain click opens the task in this app; modified clicks keep the browser's link actions.
  function openTask(event: MouseEvent, uid: string): void {
    if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey)
      return
    event.preventDefault()
    onOpenIssue(uid)
  }
</script>

<div class="matches">
  <p class="matches-note" role="status">
    <strong><TriangleAlertIcon aria-hidden="true" />{matchesLabel(tasks.length)}</strong>
    <span>Add again to create it anyway.</span>
  </p>
  {#each tasks as task (task.uid)}
    <a class="match-row" href={taskHref(task.uid)} onclick={(event) => openTask(event, task.uid)}>
      <span class="match-id">{task.short_id}</span>
      <span class="match-title">{task.title}</span>
    </a>
  {/each}
</div>

<style>
  .matches {
    display: flex;
    flex-direction: column;
    padding: 8px 10px;
    border: 1px solid color-mix(in srgb, var(--accent-amber) 40%, transparent);
    border-radius: var(--radius-sm);
    background: color-mix(in srgb, var(--accent-amber) 12%, transparent);
  }

  .matches-note {
    display: flex;
    flex-wrap: wrap;
    gap: 2px 8px;
    margin: 0 0 4px;
    font-size: var(--font-size-sm);
  }

  .matches-note strong {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    color: var(--accent-amber);
  }

  .matches-note strong :global(svg) {
    flex: none;
    width: 14px;
    height: 14px;
  }

  .matches-note span {
    color: var(--text-secondary);
  }

  .match-row {
    display: flex;
    align-items: center;
    gap: 8px;
    margin: 0 -6px;
    padding: 3px 6px;
    border-radius: var(--radius-sm);
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    text-decoration: none;
  }

  .match-row:hover {
    background: var(--bg-surface-hover);
  }

  .match-id {
    flex: none;
    color: var(--text-secondary);
    font-family: var(--font-mono);
  }

  .match-title {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
</style>
