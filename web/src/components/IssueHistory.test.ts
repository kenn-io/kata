import { cleanup, fireEvent, render, screen } from '@testing-library/svelte'
import { afterEach, describe, expect, it } from 'vitest'

import type { KataTaskEvent } from '../lib/kata/types'
import IssueHistory from './IssueHistory.svelte'

function event(uid: string, created_at: string): KataTaskEvent {
  return {
    event_id: 1,
    event_uid: uid,
    origin_instance_uid: 'instance-a',
    type: 'issue.commented',
    project_id: 1,
    project_uid: 'project-a',
    project_name: 'example-project',
    actor: 'user-a',
    created_at,
  }
}

async function renderHistory(options: Parameters<typeof render<typeof IssueHistory>>[1]) {
  const result = render(IssueHistory, options)
  await fireEvent.click(screen.getByRole('button', { name: 'Show history' }))
  return result
}

afterEach(cleanup)

describe('IssueHistory', () => {
  it('prefixes retained contribution on the existing description line', async () => {
    const { container } = await renderHistory({
      props: {
        events: [{ ...event('display', '2026-08-01T12:00:00Z'), attributed_teammate: 'writer' }],
      },
    })
    expect(container.querySelector('.event-label')?.textContent).toContain('user-a / writer')
  })

  it.each([
    ['pi', '00000000-0000-4000-8000-000000000001'],
    ['opencode', 'ses_0123456789AbCd'],
  ])('shows the closing session and its optional AgentsView link: %s', async (agent, id) => {
    const closed = {
      ...event('close-a', '2026-08-01T12:00:00Z'),
      type: 'issue.closed',
      payload: {
        transcript: {
          agent,
          session_id: id,
          url: `https://agentsview.example/sessions/${agent}/${id}`,
        },
      },
    }
    await renderHistory({ props: { events: [closed] } })
    const link = screen.getByRole('link', {
      name: `Session: ${agent} ${id}`,
    })
    expect(link.getAttribute('href')).toBe(closed.payload.transcript.url)
    expect(link.getAttribute('rel')).toContain('noreferrer')
  })

  it('shows the session on an edit', async () => {
    const edited = {
      ...event('edit-a', '2026-08-01T12:00:00Z'),
      type: 'issue.updated',
      payload: { transcript: { agent: 'pi', session_id: 'session-1' } },
    }
    await renderHistory({ props: { events: [edited] } })
    expect(screen.getByText('Session: pi session-1')).toBeTruthy()
  })

  it('uses the display link while retaining the recorded session locator', async () => {
    const closed = {
      ...event('close-display', '2026-08-01T12:00:00Z'),
      type: 'issue.closed',
      transcript_url: 'https://new.example/sessions/pi/session-1',
      payload: {
        transcript: {
          agent: 'pi',
          session_id: 'session-1',
          url: 'https://old.example/sessions/pi/session-1',
        },
      },
    }
    await renderHistory({ props: { events: [closed] } })
    expect(screen.getByRole('link', { name: 'Session: pi session-1' }).getAttribute('href')).toBe(
      closed.transcript_url,
    )
    expect(closed.payload.transcript.url).toBe('https://old.example/sessions/pi/session-1')
  })

  it.each([
    undefined,
    'javascript:alert(1)',
    'https://user:secret@agentsview.example',
    'https://agentsview.example?token=secret',
    'https://agentsview.example/#secret',
  ])('keeps provenance readable without an unsafe link: %s', async (url) => {
    await renderHistory({
      props: {
        events: [
          {
            ...event('close-b', '2026-08-01T12:00:00Z'),
            type: 'issue.closed',
            payload: {
              transcript: {
                agent: 'claude',
                session_id: '00000000-0000-4000-8000-000000000002',
                url,
              },
            },
          },
        ],
      },
    })
    expect(screen.getByText(/Session: claude 00000000-0000-4000-8000-000000000002/)).toBeTruthy()
    expect(screen.queryByRole('link')).toBeNull()
  })

  it.each([
    null,
    [],
    ...['/private/chat.jsonl', '..', 'session other', 'session#other', '', 'a'.repeat(129)].map(
      (session_id) => ({ agent: 'codex', session_id }),
    ),
    ...[undefined, '', '-pi', 'pi/omp', 'a'.repeat(33)].map((agent) => ({
      agent,
      session_id: '00000000-0000-4000-8000-000000000001',
    })),
    {
      agent: 'Pi',
      session_id: '00000000-0000-4000-8000-000000000001',
      url: 'https://agentsview.example/sessions/pi/00000000-0000-4000-8000-000000000001',
    },
  ])('omits malformed session coordinates: %s', async (transcript) => {
    await renderHistory({
      props: {
        events: [
          {
            ...event('close-c', '2026-08-01T12:00:00Z'),
            type: 'issue.closed',
            payload: { transcript },
          },
        ],
      },
    })
    expect(screen.queryByText(/Session:/)).toBeNull()
    expect(screen.queryByRole('link')).toBeNull()
  })

  it('shows when each event happened beside its description', async () => {
    const { container } = await renderHistory({
      props: { events: [event('event-a', '2026-08-01T12:00:00Z')] },
    })

    const row = screen.getByRole('listitem')
    const time = row.querySelector('time[datetime="2026-08-01T12:00:00Z"]')
    expect(time).not.toBeNull()
    expect(time?.textContent?.trim()).not.toBe('')
    expect(time?.getAttribute('title')).toMatch(/2026/)
    expect(container.querySelectorAll('time')).toHaveLength(1)
  })

  it('omits the time for an event without a readable timestamp', async () => {
    const { container } = await renderHistory({
      props: { events: [event('event-b', 'not-a-date')] },
    })

    expect(screen.getByRole('listitem')).not.toBeNull()
    expect(container.querySelector('time')).toBeNull()
  })
})

const attachmentID = '01K7E222222222222222222222'
const frozenAttachment = {
  name: 'report.pdf',
  media_type: 'application/pdf',
  size: 12,
  docbank_version: '6f1c2e8a-2222-4222-8222-222222222222',
}
function attachmentEvent(snapshot: unknown = frozenAttachment): KataTaskEvent {
  return {
    ...event('close-document', '2026-08-01T12:00:00Z'),
    type: 'issue.closed',
    payload: {
      evidence: [
        {
          type: 'attachment',
          attachment_id: attachmentID,
          ...(snapshot === undefined ? {} : { attachment: snapshot }),
        },
      ],
    },
  }
}
it('links frozen attachment evidence to the matching panel entry', async () => {
  await renderHistory({
    props: {
      events: [attachmentEvent()],
      metadata: { [`attachment.${attachmentID}`]: frozenAttachment },
    },
  })
  expect(screen.getByRole('link', { name: /report.pdf/ }).getAttribute('href')).toBe(
    `#kata-attachment-${attachmentID}`,
  )
  expect(screen.getByRole('link', { name: 'report.pdf · 12 bytes' })).toBeTruthy()
})
it.each(['removed', 'changed'])(
  'retains the frozen descriptor when the reference is %s',
  async (state) => {
    await renderHistory({
      props: {
        events: [attachmentEvent()],
        metadata:
          state === 'removed'
            ? {}
            : {
                [`attachment.${attachmentID}`]: {
                  ...frozenAttachment,
                  name: 'new.pdf',
                  docbank_version: '6f1c2e8a-3333-4333-8333-333333333333',
                },
              },
      },
    })
    expect(screen.getByText(new RegExp(`report.pdf.*${state}`))).toBeTruthy()
    expect(screen.queryByRole('link')).toBeNull()
  },
)
it('renders legacy id-only evidence from current metadata', async () => {
  const closed = attachmentEvent()
  closed.payload = { evidence: [{ type: 'attachment', attachment_id: attachmentID }] }
  await renderHistory({
    props: { events: [closed], metadata: { [`attachment.${attachmentID}`]: frozenAttachment } },
  })
  expect(screen.getByRole('link', { name: /report.pdf/ })).toBeTruthy()
})
it('does not retarget malformed historical descriptors', async () => {
  await renderHistory({
    props: {
      events: [attachmentEvent({ name: 'bad', docbank_version: frozenAttachment.docbank_version })],
      metadata: { [`attachment.${attachmentID}`]: frozenAttachment },
    },
  })
  expect(screen.queryByRole('link')).toBeNull()
  expect(screen.getByText('Invalid attachment')).toBeTruthy()
})
