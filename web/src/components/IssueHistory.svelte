<script lang="ts">
  import type { KataTaskEvent } from '../lib/kata/types'
  import DetailSection from './DetailSection.svelte'
  import { formatTimestamp } from '@kenn-io/kit-ui/utils/time'

  import { closingAttachments } from '../lib/history/attachments'

  import { describeKataEvent } from '../lib/history/format'

  interface Props {
    events: readonly KataTaskEvent[]
    selfActor?: string | undefined
    metadata?: Record<string, unknown> | undefined
    attachmentLinks?: boolean | undefined
    pending?: boolean | undefined
  }

  let {
    events,
    selfActor = undefined,
    metadata = {},
    attachmentLinks = true,
    pending = false,
  }: Props = $props()

  const fullTimestamp = new Intl.DateTimeFormat(undefined, {
    dateStyle: 'full',
    timeStyle: 'long',
  })

  function eventTime(value: string): { short: string; full: string } | undefined {
    const parsed = new Date(value)
    if (Number.isNaN(parsed.getTime())) return undefined
    return { short: formatTimestamp(value), full: fullTimestamp.format(parsed) }
  }

  function eventSession(event: KataTaskEvent): { label: string; url?: string } | undefined {
    const value = event.payload?.transcript
    if (!value || typeof value !== 'object' || Array.isArray(value)) return undefined
    const ref = value as Record<string, unknown>
    if (
      typeof ref.agent !== 'string' ||
      ref.agent.length > 32 ||
      !/^[a-z0-9][a-z0-9-]*$/.test(ref.agent) ||
      typeof ref.session_id !== 'string' ||
      !/^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/.test(ref.session_id)
    ) {
      return undefined
    }

    const session: { label: string; url?: string } = {
      label: `Session: ${ref.agent} ${ref.session_id}`,
    }
    const link = event.transcript_url ?? ref.url
    if (typeof link === 'string') {
      try {
        const url = new URL(link)
        if (
          (url.protocol === 'http:' || url.protocol === 'https:') &&
          !url.username &&
          !url.password &&
          !link.includes('?') &&
          !link.includes('#')
        ) {
          session.url = link
        }
      } catch {
        // A valid identifier remains useful without a usable locator.
      }
    }
    return session
  }
</script>

<DetailSection
  title="History"
  count={pending ? undefined : events.length}
  empty={!pending && events.length === 0 ? 'No events' : undefined}
  folded={pending ? undefined : true}
>
  {#if pending}
    <p role="status" aria-label="Loading events">Loading events…</p>
  {:else}
    <ul class="events">
      {#each events as event (event.event_uid)}
        {@const descriptor = describeKataEvent(event)}
        {@const EventIcon = descriptor.icon}
        {@const time = eventTime(event.created_at)}
        {@const session = eventSession(event)}
        <li class="event-row" class:has-session={session} data-tone={descriptor.tone}>
          <span class="event-icon" aria-hidden="true">
            <EventIcon size={14} strokeWidth={1.8} />
          </span>
          <span class="event-label"
            >{event.actor === selfActor ? 'You' : event.actor}{event.attributed_teammate
              ? ` / ${event.attributed_teammate}`
              : ''}
            {descriptor.label}</span
          >
          {#if time}
            <time class="event-time" datetime={event.created_at} title={time.full}
              >{time.short}</time
            >
          {/if}
          {#each closingAttachments(event, metadata) as attachment, index (index)}
            <span class="event-session">
              {#if attachmentLinks && attachment.href}<a href={attachment.href}
                  >{attachment.label}</a
                >{:else}{attachment.label}{/if}
            </span>
          {/each}
          {#if session}
            <span class="event-session">
              {#if session.url}
                <a
                  href={session.url}
                  target="_blank"
                  rel="noopener noreferrer"
                  title="Open session in AgentsView">{session.label}</a
                >
              {:else}
                {session.label}
              {/if}
            </span>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
</DetailSection>

<style>
  p {
    margin: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }

  .events {
    margin: 0;
    padding: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    list-style: none;
  }

  .event-row {
    display: grid;
    grid-template-columns: auto minmax(0, 1fr) auto;
    align-items: baseline;
    gap: 8px;
    min-height: 24px;
  }

  /* Keep a session line with its own entry, not the next one. */
  .event-row.has-session {
    row-gap: 0;
    padding-bottom: 8px;
  }

  .event-label {
    overflow-wrap: anywhere;
  }

  .event-session {
    grid-column: 2 / -1;
    overflow-wrap: anywhere;
    font-size: var(--font-size-xs);
  }

  .event-time {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
  }

  .event-icon {
    display: inline-flex;
    align-self: start;
    padding-top: 2px;
    color: var(--text-muted);
  }

  .event-row[data-tone='positive'] .event-icon {
    color: var(--accent-green);
  }

  .event-row[data-tone='negative'] .event-icon {
    color: var(--accent-red);
  }

  .event-row[data-tone='warning'] .event-icon {
    color: var(--accent-amber);
  }
</style>
