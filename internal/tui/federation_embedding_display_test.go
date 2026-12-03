package tui

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
)

func TestFederationDetailShowsEmbeddingReuseAndProducer(t *testing.T) {
	defer snapshotInit(t)()
	status := federationStatusFixture("shared-project", "spoke")
	status.Embedding = &api.FederationEmbeddingStatus{
		State: "reused", ArtifactLimit: 32, Limited: true,
		Producer:  &db.ProjectEmbeddingProducer{ProducerInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EA", Recipe: embedding.ArtifactIdentity{Model: "example-model", Dimensions: 2}},
		Artifacts: []api.FederationEmbeddingArtifactStatus{{State: "generated"}, {State: "reused"}, {State: "incompatible"}, {State: "stored_unindexed"}},
	}
	model := setupFederationViewWithStatuses(status)
	model.federation.mode = federationModeDetail
	model.federation.cursor = 0
	model.width, model.height = 100, 80
	page := stripANSI(renderFederation(model))
	for _, want := range []string{"embedding: reused", "embedding producer: 01HZNQ7VFPK1XGD8R5MABCD4EA", "embedding recipe: example-model / 2 dimensions", "generated=1", "reused=1", "incompatible=1", "stored_unindexed=1", "4 retained / 32 limit (limited)"} {
		require.Contains(t, page, want)
	}
	t.Logf("Federation detail:\n%s", page)
}

const restoredHubError = `federation pull failed
hub returned 409: {"status":409,"error":{"code":"federation_cursor_ahead","message":"this project last synced with newer data than the server currently has","hint":"If the administrator restored a backup, run ` + "`kata federation leave <project>`" + ` on this computer. Get a fresh ` + "`kata federation join`" + ` command from the hub administrator and run it without ` + "`--adopt-existing`" + `. Changes the backup lost stay on this computer and aren't sent back. If the administrator is rebuilding the hub's local project copy, wait for its next successful sync, then retry. Ask the administrator which operation ran if you're unsure. Restore guide: https://katatracker.com/docs/operations/backup-restore/"}}`

var federationDetailFieldOrder = []string{
	"hub URL:", "credential:", "last error:", "pending push:", "pending claims:", "live claims:", "quarantine count:", "quarantine #7:", "reset blocker:", "claim violations:", "last pull success:", "last push success:", "last sync success:",
	"pull cursor:", "push cursor:", "pending push high water:", "hub project ID:", "hub project UID:", "actor:", "capabilities:", "push enabled:", "allow_insecure:", "embedding:",
}

func federationDetailModel(message string, width int) Model {
	status := federationStatusFixture("shared-project", "spoke")
	status.LastError = &message
	at := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	status.LastErrorAt = &at
	status.LiveClaimCount = 2
	status.Embedding = &api.FederationEmbeddingStatus{State: "waiting", ArtifactLimit: 32}
	model := setupFederationViewWithStatuses(status)
	model.federation.mode = federationModeDetail
	model.width, model.height = width, 22
	return model
}

// federationDetailTraversal returns each screen from the top to the final
// scroll position, reached through the routed Down key.
func federationDetailTraversal(t *testing.T, model Model) (Model, []string) {
	t.Helper()
	screens := []string{model.viewContent()}
	for range 200 {
		model, _ = model.routeFederationViewKey(tea.KeyPressMsg{Code: tea.KeyDown})
		screen := model.viewContent()
		if screen == screens[len(screens)-1] {
			return model, screens
		}
		screens = append(screens, screen)
	}
	t.Fatal("detail view never reached its final scroll position")
	return model, nil
}

func TestFederationDetailFieldOrderAndScrollEnd(t *testing.T) {
	for _, width := range []int{32, 80} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			model, screens := federationDetailTraversal(t, federationDetailModel(restoredHubError, width))
			var seen []string
			for _, screen := range screens {
				lines := strings.Split(stripANSI(screen), "\n")
				require.Len(t, lines, model.height)
				for _, line := range lines {
					require.LessOrEqual(t, runewidth.StringWidth(line), width, "%q", line)
					for _, field := range federationDetailFieldOrder {
						if strings.HasPrefix(line, field) && !slices.Contains(seen, field) {
							seen = append(seen, field)
						}
					}
				}
				require.Contains(t, screen, "[esc] back")
				require.Contains(t, screen, "[?] help")
			}
			require.Equal(t, federationDetailFieldOrder, seen)
			final := strings.Split(stripANSI(screens[len(screens)-1]), "\n")
			require.Contains(t, strings.Join(final, "\n"), "embedding: waiting")
			require.NotContains(t, final, "...", "final screen claims more fields below")
			require.Contains(t, strings.Split(stripANSI(screens[0]), "\n"), "...")
			model, _ = model.routeFederationViewKey(tea.KeyPressMsg{Code: tea.KeyUp})
			require.Equal(t, screens[len(screens)-2], model.viewContent())
			model.width = 112 - width
			require.Len(t, strings.Split(model.viewContent(), "\n"), model.height)
			require.Contains(t, model.viewContent(), "[?] help")
			model.width = width
			model.federation.statuses[0].LastError, model.federation.statuses[0].Embedding = nil, nil
			shorter := stripANSI(model.viewContent())
			require.Len(t, strings.Split(shorter, "\n"), model.height)
			require.Contains(t, shorter, "allow_insecure: true")
			require.NotContains(t, strings.Split(shorter, "\n"), "...")
		})
	}
}

func TestFederationDetailRecoveryGuideLink(t *testing.T) {
	for _, width := range []int{32, 80} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			_, screens := federationDetailTraversal(t, federationDetailModel(restoredHubError, width))
			raw := strings.Join(screens, "\n")
			require.Contains(t, raw, ansi.SetHyperlink("https://katatracker.com/docs/operations/backup-restore/"))
			require.Contains(t, raw, ansi.ResetHyperlink())
			flat := strings.Join(strings.Fields(stripANSI(raw)), " ")
			require.Contains(t, flat, "2026-12-02 12:00:00Z: federation pull failed: this project last synced with newer data than the server currently has")
			require.Contains(t, flat, "run `kata federation leave <project>` on this computer.")
			require.Contains(t, flat, "Ask the administrator which operation ran if you're unsure.")
			require.Contains(t, stripANSI(raw), "Restore guide\n")
			require.NotContains(t, flat, "katatracker.com", "the guide URL shows only as the link target")
			_, linked, found := strings.Cut(raw, ansi.SetHyperlink("https://katatracker.com/docs/operations/backup-restore/"))
			require.True(t, found)
			linked, _, found = strings.Cut(linked, ansi.ResetHyperlink())
			require.True(t, found)
			require.Equal(t, "Restore guide", ansi.Strip(linked))
			require.True(t, sgrUnderlined(linked), "the guide label is underlined so it reads as a link: %q", linked)
		})
	}
}

// sgrUnderlined reports whether any SGR sequence in s turns on underline,
// skipping the parameters of extended colors.
func sgrUnderlined(s string) bool {
	for _, match := range regexp.MustCompile(`\x1b\[([0-9;:]*)m`).FindAllStringSubmatch(s, -1) {
		params := strings.Split(match[1], ";")
		for i := 0; i < len(params); i++ {
			switch {
			case params[i] == "4" || strings.HasPrefix(params[i], "4:") && params[i] != "4:0":
				return true
			case (params[i] == "38" || params[i] == "48" || params[i] == "58") && i+1 < len(params) && params[i+1] == "5":
				i += 2
			case (params[i] == "38" || params[i] == "48" || params[i] == "58") && i+1 < len(params) && params[i+1] == "2":
				i += 4
			}
		}
	}
	return false
}

func TestFederationDetailOrdinaryError(t *testing.T) {
	message := "federation pull failed: dial tcp 192.0.2.10:7777: connect: connection refused while contacting the hub for the shared project"
	for _, width := range []int{32, 80} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			_, screens := federationDetailTraversal(t, federationDetailModel(message, width))
			raw := strings.Join(screens, "\n")
			require.NotContains(t, raw, "\x1b]8;")
			require.NotContains(t, raw, "Restore guide")
			require.Contains(t, strings.Join(strings.Fields(stripANSI(raw)), " "), "last error: 2026-12-02 12:00:00Z: "+message)
		})
	}
}

func TestFederationDetailWrapsLastErrorWithHangingIndent(t *testing.T) {
	model := federationDetailModel(restoredHubError, 80)
	model.height = 0
	page := stripANSI(renderFederation(model))
	_, errorBlock, _ := strings.Cut(page, "last error: ")
	errorBlock, _, _ = strings.Cut(errorBlock, "\npending push:")
	for _, line := range strings.Split(errorBlock, "\n")[1:] {
		if line != "" {
			require.True(t, strings.HasPrefix(line, "            "), "%q", line)
		}
	}
}

func TestFederationEmbeddingLinesWrapAndKeepUnavailableProducerExplicit(t *testing.T) {
	status := &api.FederationEmbeddingStatus{State: "waiting", ArtifactLimit: 32,
		Producer:  &db.ProjectEmbeddingProducer{ProducerInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EA", Recipe: embedding.ArtifactIdentity{Model: "example-model", Dimensions: 4001}},
		Artifacts: []api.FederationEmbeddingArtifactStatus{{State: "stored_unindexed"}},
	}
	for _, width := range []int{80, 32} {
		lines := federationEmbeddingLines(status, width)
		for _, line := range lines {
			require.LessOrEqual(t, runewidth.StringWidth(line), width)
		}
		require.Contains(t, strings.Join(lines, ""), "stored_unindexed=1")
		t.Logf("%d-column embedding status:\n%s", width, strings.Join(lines, "\n"))
	}
	lines := federationEmbeddingLines(&api.FederationEmbeddingStatus{State: "unconfigured", ArtifactLimit: 32}, 80)
	require.Contains(t, lines, "embedding producer: none")
	require.NotContains(t, strings.Join(lines, "\n"), "(limited)")
}

func TestFederationDetailContinuationLinesHangUnderValue(t *testing.T) {
	labels := append(slices.Clone(federationDetailFieldOrder), "embedding producer:", "embedding artifacts:", "embedding inventory:")
	for _, width := range []int{32, 80} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			model := federationDetailModel(restoredHubError, width)
			status := &model.federation.statuses[0]
			status.ActiveQuarantines[0].Error = "hub rejected event: references unknown issue"
			status.Embedding.Artifacts = []api.FederationEmbeddingArtifactStatus{{State: "generated"}, {State: "reused"}, {State: "incompatible"}, {State: "stored_unindexed"}}
			model.height = 0
			page := stripANSI(renderFederation(model))
			for _, pair := range []string{"generated=1", "reused=1", "incompatible=1", "stored_unindexed=1"} {
				require.Contains(t, page, pair)
			}
			_, fields, _ := strings.Cut(page, "\npending push:")
			label := "pending push:"
			for _, line := range strings.Split(fields, "\n")[1:] {
				if line == "" || strings.HasPrefix(line, "[") {
					continue
				}
				if next := slices.IndexFunc(labels, func(l string) bool { return strings.HasPrefix(line, l) }); next >= 0 {
					label = labels[next]
					continue
				}
				require.True(t, strings.HasPrefix(line, "  "), "continuation of %q starts at the left edge: %q", label, line)
				if label == "quarantine #7:" && width == 80 {
					require.Equal(t, len(label)+1, len(line)-len(strings.TrimLeft(line, " ")), "%q", line)
				}
			}
		})
	}
}
