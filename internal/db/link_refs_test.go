package db

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEventLinkEdgesAndEndpoints(t *testing.T) {
	t.Parallel()
	const (
		a = "01AAAAAAAAAAAAAAAAAAAAAAAA"
		b = "01BBBBBBBBBBBBBBBBBBBBBBBB"
		c = "01CCCCCCCCCCCCCCCCCCCCCCCC"
		d = "01DDDDDDDDDDDDDDDDDDDDDDDD"
	)

	t.Run("issue.linked related canonicalizes order", func(t *testing.T) {
		edges := EventLinkEdges("issue.linked", b, jsontext.Value(`{"from_uid":"`+b+`","to_uid":"`+a+`","type":"related"}`))
		require.Equal(t, []FoldLinkKey{{FromUID: a, ToUID: b, Type: "related"}}, edges)
		require.Equal(t, []string{a, b}, EventLinkEndpointUIDs("issue.linked", b, jsontext.Value(`{"from_uid":"`+b+`","to_uid":"`+a+`","type":"related"}`)))
	})

	t.Run("issue.unlinked prefers storage endpoints", func(t *testing.T) {
		payload := jsontext.Value(`{"from_uid":"` + b + `","to_uid":"` + a + `","link_from_uid":"` + a + `","link_to_uid":"` + b + `","type":"blocks"}`)
		require.Equal(t, []FoldLinkKey{{FromUID: a, ToUID: b, Type: "blocks"}}, EventLinkEdges("issue.unlinked", b, payload))
	})

	t.Run("issue.links_changed extracts all directions", func(t *testing.T) {
		payload := jsontext.Value(`{
			"parent_set_uid":"` + b + `",
			"parent_removed_uid":"` + c + `",
			"blocks_added_uids":["` + d + `"],
			"blocked_by_removed_uids":["` + a + `"],
			"related_added_uids":["` + a + `"]
		}`)
		edges := EventLinkEdges("issue.links_changed", b, payload)
		require.Equal(t, []FoldLinkKey{
			{FromUID: b, ToUID: b, Type: "parent"},
			{FromUID: b, ToUID: c, Type: "parent"},
			{FromUID: b, ToUID: d, Type: "blocks"},
			{FromUID: a, ToUID: b, Type: "blocks"},
			{FromUID: a, ToUID: b, Type: "related"},
		}, edges)
	})

	t.Run("issue.snapshot respects incoming orientation and ignores malformed links", func(t *testing.T) {
		payload := jsontext.Value(`{"links":[{"type":"parent","incoming":true,"to_issue_uid":"` + a + `"},{"type":"related","incoming":true,"to_issue_uid":"` + c + `"}]}`)
		require.Equal(t, []FoldLinkKey{
			{FromUID: a, ToUID: b, Type: "parent"},
			{FromUID: b, ToUID: c, Type: "related"},
		}, EventLinkEdges("issue.snapshot", b, payload))
		require.Nil(t, EventLinkEdges("issue.created", b, jsontext.Value(`{"links":{}}`)))
		require.Nil(t, EventLinkEdges("issue.created", b, jsontext.Value(`{"links":[]}`)))
	})

	t.Run("issue.moved inspects snapshot links", func(t *testing.T) {
		payload := jsontext.Value(`{"snapshot":{"links":[{"type":"blocks","to_issue_uid":"` + c + `"}]}}`)
		require.Equal(t, []FoldLinkKey{{FromUID: a, ToUID: c, Type: "blocks"}}, EventLinkEdges("issue.moved", a, payload))
		require.Nil(t, EventLinkEdges("issue.moved", a, jsontext.Value(`{"snapshot":{"links":[]}}`)))
	})
}
