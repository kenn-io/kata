package main

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestBriefReadingListShapes(t *testing.T) {
	for _, key := range []string{"context.paths", "context.urls"} {
		for _, value := range []string{`"text"`, `["ok",3]`, `["ok",null]`, `{}`} {
			t.Run(key+value, func(t *testing.T) {
				packet, err := buildBrief(t.Context(), nil, []byte(fmt.Sprintf(`{"issue":{"metadata":{"%s":%s}}}`, key, value)), "example", "example")
				require.NoError(t, err)
				require.Len(t, packet.Warnings, 1)
				require.Contains(t, packet.Warnings[0], key)
				var rendered bytes.Buffer
				require.NoError(t, printBrief(&rendered, packet, 0))
				require.Contains(t, rendered.String(), "warning=")
				require.Contains(t, rendered.String(), key)
			})
		}
		for _, value := range []string{`null`, `[]`, `["ok"]`} {
			t.Run(key+value, func(t *testing.T) {
				packet, err := buildBrief(t.Context(), nil, []byte(fmt.Sprintf(`{"issue":{"metadata":{"%s":%s}}}`, key, value)), "example", "example")
				require.NoError(t, err)
				require.Empty(t, packet.Warnings)
			})
		}
	}
	packet, err := buildBrief(t.Context(), nil, []byte(`{"issue":{"metadata":{"context.paths":"README.md","context.urls":["https://example.com"]}}}`), "example", "example")
	require.NoError(t, err)
	require.Equal(t, []string{"https://example.com"}, packet.URLs)
	require.Len(t, packet.Warnings, 1)
	require.Contains(t, packet.Warnings[0], "context.paths")

	packet, err = buildBrief(t.Context(), nil, []byte(`{"issue":{}}`), "example", "example")
	require.NoError(t, err)
	require.Empty(t, packet.Warnings)
}

func TestBriefNumericProjectIDWithUID(t *testing.T) {
	env, dir, _, target, _ := setupMoveCLIProjects(t)
	_, err := env.DB.CreateProject(t.Context(), fmt.Sprint(target.ID))
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "target issue", Author: "tester"})
	require.NoError(t, err)
	out, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), env.URL), "--workspace", dir, "brief", issue.UID, "--project", fmt.Sprint(target.ID))
	require.NoError(t, err)
	require.Contains(t, out, issue.Title)
}
