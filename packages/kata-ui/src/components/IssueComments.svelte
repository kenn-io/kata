<script lang="ts">
  import { tick } from 'svelte'
  import CommentRelations from './CommentRelations.svelte'
  import { Avatar, Button, Markdown } from '@kenn-io/kit-ui'
  import {
    formatRelativeTime as timeAgo,
    formatTimestamp as localDateTimeLabel,
  } from '@kenn-io/kit-ui/utils/time'

  import CreationAttribution from './CreationAttribution.svelte'
  import { authorName } from '../authorName.js'
  import type {
    KataIssueDetailModel,
    KataIssueDetailProps,
    KataReplyKind,
    KataCommentLink,
  } from '../types.js'

  interface Props {
    issueUID: string
    comments: KataIssueDetailModel['comments']
    onOpenComment?: KataIssueDetailProps['onOpenComment']
    onReplyComment?: KataIssueDetailProps['onReplyComment']
    actionsDisabled?: boolean
    selectedCommentUID?: string | undefined
    pending?: boolean | undefined
  }

  let {
    comments,
    issueUID,
    onOpenComment,
    onReplyComment,
    actionsDisabled = false,
    selectedCommentUID,
    pending = false,
  }: Props = $props()
  let listElement = $state<HTMLOListElement>()
  let requestedCommentUID: string | undefined
  let focusedCommentUID: string | undefined
  $effect(() => {
    const uid = selectedCommentUID
    const list = listElement
    const available = comments.some((comment) => comment.uid === uid)
    if (requestedCommentUID !== uid) {
      requestedCommentUID = uid
      focusedCommentUID = undefined
    }
    if (!uid || !list || !available || focusedCommentUID === uid) return
    void tick().then(() => {
      if (selectedCommentUID !== uid || listElement !== list || focusedCommentUID === uid) return
      const target = [...list.querySelectorAll<HTMLElement>('li')].find(
        (item) => item.id === `comment-${uid}`,
      )
      if (!target) return
      target.scrollIntoView?.({ block: 'nearest' })
      target.focus({ preventScroll: true })
      focusedCommentUID = uid
    })
  })
  const kinds: KataReplyKind[] = ['reply', 'confirm', 'refute', 'supersede']
  function linkLabel(link: KataCommentLink): string {
    const contribution = link.attributed_teammate ?? link.teammate
    return `${({ reply: 'Replies to', confirm: 'Confirms', refute: 'Refutes', supersede: 'Supersedes', accept_risk: 'Accepts risk of' } as Record<string, string>)[link.kind] ?? link.kind} ${link.handle ?? `(${link.status ?? 'unresolved'})`}${link.author ? ` (${authorName(link.author)}${contribution ? ` / ${contribution}` : ''})` : ''}${link.status && link.handle ? ` (${link.status})` : ''}`
  }
  function open(link: KataCommentLink, sourceUID?: string): void {
    if (link.issue_uid && link.uid)
      onOpenComment?.(
        link.issue_uid,
        link.uid,
        sourceUID ? { issueUID, commentUID: sourceUID } : undefined,
      )
  }
</script>

<section class="detail-section" aria-labelledby="kata-comments-heading">
  <h3 id="kata-comments-heading">
    Comments{#if comments.length > 0}<span class="count">{comments.length}</span>{/if}
  </h3>
  {#if pending}
    <p role="status" aria-label="Loading comments">Loading comments…</p>
  {:else if comments.length === 0}
    <p>No comments.</p>
  {:else}
    {#if onReplyComment && comments.some((comment) => comment.uid && comment.handle)}
      <p>
        On a finding, Confirm means you verified the fix and resolves the finding. Use Reply to
        report reproduction.
      </p>
    {/if}
    <ol bind:this={listElement}>
      {#each comments as comment (comment.id)}
        {@const contribution = comment.attributedTeammate ?? comment.teammate}
        {@const author = authorName(comment.author)}
        <li
          id={comment.uid ? `comment-${comment.uid}` : undefined}
          class:selected={selectedCommentUID !== undefined && comment.uid === selectedCommentUID}
          tabindex="-1"
        >
          <header>
            {#if comment.handle}<span class="handle">{comment.handle}</span>{/if}
            {#if comment.editedAt}<span title={localDateTimeLabel(comment.editedAt)}>(edited)</span
              >{/if}
            <Avatar name={author} initials={author.slice(0, 1).toUpperCase()} tone="neutral" decorative size={20} />
            <strong>{contribution ? `${author} / ${contribution}` : author}</strong>
            <time datetime={comment.createdAt} title={localDateTimeLabel(comment.createdAt)}
              >{timeAgo(comment.createdAt)}</time
            >
          </header>
          <CreationAttribution creation={comment.creation} />
          {#if comment.findingSeverity}
            <p>
              {`Finding: ${comment.findingSeverity}${comment.findingScope ? ` · scope: ${comment.findingScope}` : ''}`}
            </p>
          {/if}
          {#if comment.reply}
            <div class="comment-link">
              ↳ <Button
                size="sm"
                label={linkLabel(comment.reply)}
                disabled={!onOpenComment || !comment.reply.issue_uid || !comment.reply.uid}
                onclick={() => open(comment.reply!, comment.uid)}
              />
              {#if comment.reply.target_edited}<span>Target edited after this reply</span>{/if}
            </div>
          {/if}
          <Markdown source={comment.body} class="comment-body" />
          <CommentRelations
            links={comment.backlinks ?? []}
            partial={comment.backlinksPartial ?? false}
            onOpen={onOpenComment ? (link: KataCommentLink) => open(link, comment.uid) : undefined}
          />
          {#if onReplyComment && comment.uid && comment.handle}
            <div class="reply-actions">
              {#each kinds as kind (kind)}<Button
                  size="sm"
                  label={kind[0]!.toUpperCase() + kind.slice(1)}
                  disabled={actionsDisabled}
                  onclick={() => onReplyComment?.(comment.uid!, kind)}
                />{/each}
            </div>
          {/if}
        </li>
      {/each}
    </ol>
  {/if}
</section>

<style>
  li.selected {
    background: var(--bg-inset, #ecedf2);
    outline: 1px solid var(--border-muted, #e2e4e8);
  }
  .comment-link,
  .reply-actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-3, 6px);
    margin-block: var(--space-3, 6px);
  }
  .handle {
    font-family: var(--font-mono, monospace);
  }
  .detail-section {
    min-width: 0;
  }

  h3 {
    margin: 0 0 var(--space-2, 4px);
    color: var(--text-primary, #202124);
    font-size: var(--font-size-md, 0.8125rem);
    font-weight: var(--font-weight-semibold, 600);
  }

  .count {
    margin-left: var(--space-3, 6px);
    color: var(--text-muted, #656a73);
    font-weight: var(--font-weight-medium, 500);
  }

  ol {
    margin: 0;
    padding: 0;
    list-style: none;
  }

  li {
    padding: var(--space-5, 12px) 0;
  }

  li + li {
    border-top: 1px solid var(--border-muted, #e2e4e8);
  }

  header {
    display: flex;
    align-items: center;
    gap: var(--space-4, 8px);
    margin-bottom: var(--space-3, 6px);
    font-size: var(--font-size-sm, 0.75rem);
  }

  strong {
    font-weight: var(--font-weight-semibold, 600);
  }

  time,
  p {
    color: var(--text-muted, #656a73);
  }

  p {
    margin: 0;
  }

  /* Indent the body under the author so the avatar column stays clear. */
  li > :global(.comment-body) {
    padding-left: 28px;
  }
</style>
