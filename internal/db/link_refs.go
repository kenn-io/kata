package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
)

// CanonicalFoldLinkKey normalizes a link key the same way FoldProjection.setLink
// does: undirected "related" edges store the lexicographically smaller UID first.
func CanonicalFoldLinkKey(fromUID, toUID, typ string) FoldLinkKey {
	if typ == "related" && fromUID > toUID {
		fromUID, toUID = toUID, fromUID
	}
	return FoldLinkKey{FromUID: fromUID, ToUID: toUID, Type: typ}
}

// EventLinkEdges returns the canonical link edges touched by one event payload,
// matching the exact decoding rules of FoldProjection.Apply.
func EventLinkEdges(eventType, issueUID string, payload jsontext.Value) []FoldLinkKey {
	if len(payload) == 0 {
		return nil
	}
	switch eventType {
	case "issue.linked":
		p := PayloadMap(payload)
		typ, ok := stringValue(p["type"])
		from, fromOK := stringValue(p["from_uid"])
		to, toOK := stringValue(p["to_uid"])
		if !ok || !fromOK || !toOK || typ == "" || from == "" || to == "" {
			return nil
		}
		return []FoldLinkKey{CanonicalFoldLinkKey(from, to, typ)}
	case "issue.unlinked":
		p := PayloadMap(payload)
		typ, ok := stringValue(p["type"])
		from, fromOK := stringValue(p["from_uid"])
		to, toOK := stringValue(p["to_uid"])
		if !ok || !fromOK || !toOK || typ == "" {
			return nil
		}
		if linkFrom, okA := stringValue(p["link_from_uid"]); okA {
			if linkTo, okB := stringValue(p["link_to_uid"]); okB {
				from, to = linkFrom, linkTo
			}
		}
		if from == "" || to == "" {
			return nil
		}
		return []FoldLinkKey{CanonicalFoldLinkKey(from, to, typ)}
	case "issue.links_changed":
		if issueUID == "" {
			return nil
		}
		p := PayloadMap(payload)
		var out []FoldLinkKey
		add := func(from, to, typ string) {
			if from != "" && to != "" {
				out = append(out, CanonicalFoldLinkKey(from, to, typ))
			}
		}
		if uid, ok := stringValue(p["parent_set_uid"]); ok {
			add(issueUID, uid, "parent")
		}
		if uid, ok := stringValue(p["parent_removed_uid"]); ok {
			add(issueUID, uid, "parent")
		}
		for _, uid := range stringSlice(p["blocks_added_uids"]) {
			add(issueUID, uid, "blocks")
		}
		for _, uid := range stringSlice(p["blocks_removed_uids"]) {
			add(issueUID, uid, "blocks")
		}
		for _, uid := range stringSlice(p["blocked_by_added_uids"]) {
			add(uid, issueUID, "blocks")
		}
		for _, uid := range stringSlice(p["blocked_by_removed_uids"]) {
			add(uid, issueUID, "blocks")
		}
		for _, uid := range stringSlice(p["related_added_uids"]) {
			add(issueUID, uid, "related")
		}
		for _, uid := range stringSlice(p["related_removed_uids"]) {
			add(issueUID, uid, "related")
		}
		return out
	case "issue.created", "issue.snapshot":
		return documentPayloadLinkEdges(issueUID, payload)
	case "issue.moved":
		p := PayloadMap(payload)
		raw := p["snapshot"]
		if len(raw) == 0 || string(raw) == "null" {
			return nil
		}
		return documentPayloadLinkEdges(issueUID, raw)
	default:
		return nil
	}
}

func documentPayloadLinkEdges(issueUID string, payload jsontext.Value) []FoldLinkKey {
	if issueUID == "" || len(payload) == 0 {
		return nil
	}
	var doc struct {
		Links []IssueDocumentLink `json:"links"`
	}
	if err := json.Unmarshal(payload, &doc); err != nil || len(doc.Links) == 0 {
		return nil
	}
	out := make([]FoldLinkKey, 0, len(doc.Links))
	for _, link := range doc.Links {
		if link.ToIssueUID == "" || link.Type == "" {
			continue
		}
		from, to := issueUID, link.ToIssueUID
		if link.Incoming && link.Type != "related" {
			from, to = to, from
		}
		out = append(out, CanonicalFoldLinkKey(from, to, link.Type))
	}
	return out
}

// EventLinkEndpointUIDs returns the sorted distinct issue UIDs referenced by
// any link edge in an event payload.
func EventLinkEndpointUIDs(eventType, issueUID string, payload jsontext.Value) []string {
	edges := EventLinkEdges(eventType, issueUID, payload)
	if len(edges) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(edges)*2)
	out := make([]string, 0, len(edges)*2)
	add := func(uid string) {
		if uid == "" {
			return
		}
		if _, ok := seen[uid]; ok {
			return
		}
		seen[uid] = struct{}{}
		out = append(out, uid)
	}
	for _, edge := range edges {
		add(edge.FromUID)
		add(edge.ToUID)
	}
	slices.Sort(out)
	return out
}
