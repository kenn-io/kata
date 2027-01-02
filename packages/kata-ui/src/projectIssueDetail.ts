import type {
  KataAttachment,
  KataChecklistItem,
  KataCreationAttributionModel,
  KataCreationAttributionWire,
  KataIssueDetailModel,
  KataIssueDetailWire,
} from "./types.js";

export function creationFor(
  wire: KataCreationAttributionWire & { author?: string | undefined },
): {
  creation?: KataCreationAttributionModel;
} {
  if (!wire.verification) return {};
  const verification =
    wire.verification === "verified" || wire.verification === "pending"
      ? wire.verification
      : "legacy";
  return {
    creation: {
      verification,
      sourceActor: wire.source_actor || wire.author || "",
      ...(wire.teammate === undefined ? {} : { teammate: wire.teammate }),
      ...(verification === "verified" && wire.accountable_actor
        ? { accountableActor: wire.accountable_actor }
        : {}),
    },
  };
}

function referenceFor(issue: {
  uid: string;
  qualified_id?: string | undefined;
  short_id?: string | undefined;
}): string {
  return issue.qualified_id ?? issue.short_id ?? issue.uid;
}

function projectReference(issue: {
  uid: string;
  qualified_id?: string | undefined;
  short_id?: string | undefined;
  title?: string | undefined;
  status?: string | undefined;
}): KataIssueDetailModel["children"][number] {
  return {
    uid: issue.uid,
    reference: referenceFor(issue),
    title: issue.title ?? "",
    status: issue.status ?? "",
  };
}

function relationFor(
  link: NonNullable<KataIssueDetailWire["links"]>[number],
  selectedUID: string,
): string {
  if (link.type === "parent")
    return link.from.uid === selectedUID ? "parent" : "child";
  if (link.type === "blocks")
    return link.to.uid === selectedUID ? "blocked_by" : "blocks";
  return "related";
}

function validAttachment(value: unknown): value is KataAttachment {
  const raw = value as Record<string, unknown>;
  return (
    typeof raw === "object" &&
    raw !== null &&
    !Array.isArray(raw) &&
    typeof raw.name === "string" &&
    typeof raw.media_type === "string" &&
    typeof raw.size === "number" &&
    typeof raw.docbank_version === "string"
  );
}

function validChecklistItem(value: unknown): value is KataChecklistItem {
  const raw = value as Record<string, unknown> | null;
  return (
    typeof raw?.id === "string" &&
    typeof raw.text === "string" &&
    typeof raw.done === "boolean"
  );
}

export function projectIssueDetail(
  wire: KataIssueDetailWire,
): KataIssueDetailModel {
  const { issue } = wire;
  const labels = issue.labels ?? wire.labels?.map((label) => label.label) ?? [];
  const parent =
    wire.parent == null ? undefined : projectReference(wire.parent);
  const children = (wire.children ?? []).map(projectReference);
  const representedRelationships = new Set<string>();
  if (parent) representedRelationships.add(`parent:${parent.uid}`);
  for (const child of children)
    representedRelationships.add(`child:${child.uid}`);
  const links: KataIssueDetailModel["links"] = [];
  for (const link of wire.links ?? []) {
    const peer = link.from.uid === issue.uid ? link.to : link.from;
    const relation = relationFor(link, issue.uid);
    const relationshipKey = `${relation}:${peer.uid}`;
    if (representedRelationships.has(relationshipKey)) continue;
    representedRelationships.add(relationshipKey);
    links.push({
      id: String(link.id),
      relation,
      peerUID: peer.uid,
      peerReference: referenceFor(peer),
      peerStatus: peer.status ?? "",
    });
  }
  const projected: KataIssueDetailModel = {
    issue: {
      uid: issue.uid,
      projectUID: issue.project_uid ?? "",
      projectName: issue.project_name ?? "",
      reference: referenceFor(issue),
      title: issue.title,
      body: issue.body ?? "",
      attachments: Object.fromEntries(
        Object.entries(issue.metadata ?? {})
          .sort(([a], [b]) => (a < b ? -1 : 1))
          .flatMap(([key, raw]) => {
            if (!key.startsWith("attachment.") || !validAttachment(raw))
              return [];
            return [[key.slice("attachment.".length), raw]];
          }),
      ),
      status: issue.status,
      ...creationFor(issue),
      ...(issue.owner === undefined ? {} : { owner: issue.owner }),
      ...(issue.priority === undefined ? {} : { priority: issue.priority }),
      ...(issue.metadata?.scheduled_on === undefined
        ? {}
        : { scheduledOn: issue.metadata.scheduled_on }),
      ...(issue.metadata?.deadline_on === undefined
        ? {}
        : { deadlineOn: issue.metadata.deadline_on }),
      checklist: (Array.isArray(issue.metadata?.checklist)
        ? issue.metadata.checklist
        : []
      )
        .filter(validChecklistItem)
        .map((item) => ({ ...item })),
      labels: [...labels],
      ...(issue.updated_at === undefined
        ? {}
        : { updatedAt: issue.updated_at }),
    },
    comments: (wire.comments ?? []).map((comment) => ({
      id: String(comment.id),
      ...(comment.uid === undefined ? {} : { uid: comment.uid }),
      ...(comment.handle === undefined ? {} : { handle: comment.handle }),
      ...(comment.reply === undefined ? {} : { reply: { ...comment.reply } }),
      ...(comment.backlinks === undefined
        ? {}
        : { backlinks: comment.backlinks.map((link) => ({ ...link })) }),
      ...(comment.edited_at === undefined
        ? {}
        : { editedAt: comment.edited_at }),
      ...(comment.backlinks_truncated === undefined
        ? {}
        : { backlinksPartial: comment.backlinks_truncated }),
      author: comment.author,
      ...creationFor(comment),
      ...(comment.teammate === undefined ? {} : { teammate: comment.teammate }),
      ...(comment.attributed_teammate == null
        ? {}
        : { attributedTeammate: comment.attributed_teammate }),
      body: comment.body,
      createdAt: comment.created_at,
    })),
    links,
    children,
    pendingClaims: (wire.pending_claims ?? []).map((claim) => ({
      holder: claim.holder,
      kind: claim.claim_kind ?? "",
      purpose: claim.purpose ?? "",
    })),
  };

  if (parent) projected.parent = parent;
  if (wire.claim !== undefined && wire.claim !== null) {
    projected.claim = {
      holder: wire.claim.holder,
      kind: wire.claim.claim_kind ?? "",
      purpose: wire.claim.purpose ?? "",
    };
  }

  return projected;
}
