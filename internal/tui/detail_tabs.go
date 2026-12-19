package tui

import (
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"

	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
)

// tabState carries the per-tab loading / error markers from the model
// to the renderer. A non-nil err takes priority over loading; both
// short-circuit the entry-list path so the user gets a clear hint.
type tabState struct {
	commentLinkCursor int
	loading           bool
	err               error
	// attachments is the issue's current attachment references by ID, nil
	// while the issue is not loaded. The events tab compares closes with it.
	attachments map[string]metadata.Attachment
}

// commentChunks builds the chunk slice for the comments tab. Each
// non-placeholder chunk is one comment: cursor marker + author + dim
// timestamp, followed by indented Markdown comment body and a blank
// separator. Empty / loading / errored states return a single
// placeholder chunk via tabPlaceholder. The chunks ARE the rendered
// content — detailDocumentLines emits them directly without a second
// markdown pass.
func commentChunks(cs []CommentEntry, width, cursor int, ts tabState) []entryChunk {
	if placeholder := tabPlaceholder(ts, "comments", "(no comments)", len(cs)); placeholder != nil {
		return []entryChunk{*placeholder}
	}
	chunks := make([]entryChunk, 0, len(cs))
	authorW := commentAuthorWidth(cs, width)
	for i, c := range cs {
		author := padToWidth(commentAuthorStyle(commentAttribution(c)), authorW)
		header := fmt.Sprintf("%s  %s", author, subtleStyle.Render(formatDocumentTime(c.CreatedAt)))
		if c.Handle != "" {
			header = sanitizeForDisplay(c.Handle) + "  " + header
		}
		if c.EditedAt != nil {
			header += "  (edited)"
		}
		// Preserve the full header and cursor gutter before adding indentation.
		depth := min(c.depth, max(0, (width-max(32, ansi.StringWidth(header)+2))/2))
		renderWidth := width - 2*depth
		lines := []string{applyActivityCursor(header, i == cursor)}
		for _, row := range creationAttributionLines(c.AttributionView, c.Author, c.Teammate, max(1, renderWidth-2)) {
			lines = append(lines, "  "+subtleStyle.Render(row))
		}
		if c.FindingSeverity != "" {
			finding := "Finding: " + c.FindingSeverity
			if c.FindingScope != "" {
				finding += " · scope: " + c.FindingScope
			}
			if c.FindingStatus != "" {
				finding += " · status: " + c.FindingStatus
			}
			lines = append(lines, wrapDetailRow("  ", sanitizeForDisplay(finding), renderWidth)...)
		}
		if tags := commentTags(c.Backlinks); tags != "" {
			lines = append(lines, wrapCommentTags(tags, renderWidth)...)
		}
		if c.Reply != nil {
			r := c.Reply
			label := r.Handle
			if label == "" {
				label = "(" + r.Status + ")"
			}
			line := "  ↳ " + commentOutgoingLabel(r.Kind) + " " + label
			if r.Author != "" {
				line += " by " + authorname.Display(r.Author)
				if contribution := db.CommentDisplayContribution(r.AttributedTeammate, r.Teammate); contribution != "" {
					line += " / " + contribution
				}
			}
			if r.Status != "" && r.Handle != "" {
				line += " (" + r.Status + ")"
			}
			if r.TargetEdited {
				line += " — Target edited after this reply"
			}
			lines = append(lines, wrapDetailRow("  ", strings.TrimPrefix(sanitizeForDisplay(line), "  "), renderWidth)...)
		}

		for _, ln := range renderMarkdownLines(c.Body, max(1, renderWidth-2)) {
			lines = append(lines, "  "+ln)
		}

		lines = append(lines, commentRelationSummaryLines(c, renderWidth)...)
		if c.UID != "" && i == cursor {
			lines = append(lines, wrapDetailRow("  ", "R typed reply · [/] select evidence · Enter open · Esc back", renderWidth)...)
			lines = append(lines, commentEvidenceLines(c, renderWidth, ts.commentLinkCursor)...)
		}
		lines = indentLines(lines, depth)
		for _, leaf := range c.leaves {
			leafDepth := min(leaf.depth, max(0, (width-32)/2))
			leafWidth := width - 2*leafDepth
			rows := wrapDetailRow("  ", "↳ "+sanitizeForDisplay(leaf.link.Kind)+" "+commentEvidenceHeader(leaf.link), leafWidth)
			if leaf.link.TargetEdited {
				rows = append(rows, wrapDetailRow("  ", "Target edited after this reply", leafWidth)...)
			}
			lines = append(lines, indentLines(rows, leafDepth)...)
		}
		lines = append(lines, "")
		chunks = append(chunks, entryChunk{lines: lines})
	}
	return chunks
}

func wrapCommentTags(tags string, width int) []string {
	rows := strings.Split(ansi.Hardwrap(tags, max(width-2, 1), true), "\n")
	for i := range rows {
		rows[i] = "  " + rows[i]
	}
	return rows
}

// eventChunks builds the chunk slice for the events tab. Most events
// produce a single-line chunk:
// "[type] timestamp actor — description". issue.closed events expand
// to additional indented lines surfacing the close message and each
// evidence item so reviewers can audit the close from the events tab
// without dropping to `kata audit closes`; issue.soft_deleted events with
// a reason add wrapped "reason:" rows.
func eventChunks(es []EventLogEntry, width, cursor int, ts tabState) []entryChunk {
	if placeholder := tabPlaceholder(ts, "events", "(no events yet)", len(es)); placeholder != nil {
		return []entryChunk{*placeholder}
	}
	chunks := make([]entryChunk, 0, len(es))
	for i, e := range es {
		chunks = append(chunks, entryChunk{lines: eventChunkLines(e, width, i == cursor, ts.attachments)})
	}
	return chunks
}

// linkChunks builds one single-line chunk per link:
// "[type] → #to ← #from  by author @ timestamp". The "(open|closed)"
// status isn't on the LinkEntry projection; pressing Enter jumps to
// the target. Type is daemon-defined; Author is agent-supplied and is
// sanitized so a malicious link author can't push the terminal around.
// Task 18 owns the final visual shape (kata#abc4 qualified rendering);
// this commit only swaps the wire field names so the package compiles
// against the new LinkEntry shape.
func linkChunks(ls []LinkEntry, width, cursor int, ts tabState) []entryChunk {
	_ = width
	if placeholder := tabPlaceholder(ts, "links", "(no links)", len(ls)); placeholder != nil {
		return []entryChunk{*placeholder}
	}
	chunks := make([]entryChunk, 0, len(ls))
	for i, l := range ls {
		line := fmt.Sprintf("[%s] → #%s ← #%s  by %s @ %s",
			l.Type, l.To.ShortID, l.From.ShortID,
			sanitizeForDisplay(authorname.Display(l.Author)), fmtTime(l.CreatedAt))
		chunks = append(chunks, entryChunk{lines: []string{
			applyActivityCursor(line, i == cursor),
		}})
	}
	return chunks
}

// renderCommentsTab / renderEventsTab / renderLinksTab assemble the
// chunks into a windowed, height-bounded view. The chunk-builders
// above are also reachable via detailModel.activeChunks for the
// unified detail document; the per-tab renderers stay for tests that
// need windowing behaviour at a fixed height.
func renderCommentsTab(cs []CommentEntry, width, height, cursor int, ts tabState) string {
	chunks := commentChunks(cs, width, cursor, ts)
	if len(chunks) == 0 {
		return ""
	}
	if isPlaceholderChunks(chunks, ts, len(cs)) {
		return assembleTab(nil, chunks, width, height, -1)
	}
	return assembleTab(nil, chunks, width, height, cursor)
}

func renderEventsTab(es []EventLogEntry, width, height, cursor int, ts tabState) string {
	chunks := eventChunks(es, width, cursor, ts)
	if len(chunks) == 0 {
		return ""
	}
	if isPlaceholderChunks(chunks, ts, len(es)) {
		return assembleTab(nil, chunks, width, height, -1)
	}
	return assembleTab(nil, chunks, width, height, cursor)
}

func renderLinksTab(ls []LinkEntry, width, height, cursor int, ts tabState) string {
	chunks := linkChunks(ls, width, cursor, ts)
	if len(chunks) == 0 {
		return ""
	}
	if isPlaceholderChunks(chunks, ts, len(ls)) {
		return assembleTab(nil, chunks, width, height, -1)
	}
	return assembleTab(nil, chunks, width, height, cursor)
}

// isPlaceholderChunks reports whether the chunks slice represents a
// loading / errored / empty placeholder rather than rendered entries.
// The per-tab renderers pass cursor=-1 to assembleTab in that case so
// windowChunkBounds doesn't try to anchor on a fake "row 0".
func isPlaceholderChunks(chunks []entryChunk, ts tabState, n int) bool {
	if len(chunks) != 1 {
		return false
	}
	return ts.err != nil || ts.loading || n == 0
}

// tabPlaceholder returns the chunk to render in lieu of the entry list
// when the tab is loading, errored, or empty. Returns nil when the
// caller should render the entries normally.
func tabPlaceholder(ts tabState, tab, emptyHint string, n int) *entryChunk {
	if ts.err != nil {
		return &entryChunk{lines: []string{
			errorStyle.Render(tab + ": " + ts.err.Error()),
		}}
	}
	if ts.loading {
		return &entryChunk{lines: []string{statusStyle.Render("(loading…)")}}
	}
	if n == 0 {
		return &entryChunk{lines: []string{statusStyle.Render(emptyHint)}}
	}
	return nil
}

// entryChunk groups the lines that belong to one tab entry. Comments
// produce multi-line chunks (header + wrapped body + separator);
// events and links produce one-line chunks. Windowing operates on
// chunk granularity so a cursor at entry N never lands on a partial
// row.
type entryChunk struct {
	lines []string
}

func commentAuthorStyle(author string) string {
	return titleStyle.Render(sanitizeForDisplay(author))
}

func commentAuthorWidth(cs []CommentEntry, availableWidth int) int {
	width := 0
	for _, c := range cs {
		w := runewidth.StringWidth(sanitizeForDisplay(commentAttribution(c)))
		if db.CommentDisplayContribution(c.AttributedTeammate, c.Teammate) == "" {
			w = min(w, 16)
		}
		width = max(width, w)
	}
	return min(width, max(1, availableWidth-16))
}
func commentAttribution(c CommentEntry) string {
	contribution := db.CommentDisplayContribution(c.AttributedTeammate, c.Teammate)
	if contribution == "" {
		return authorname.Display(c.Author)
	}
	return authorname.Display(c.Author) + " / " + contribution
}

// applyActivityCursor prefixes activity rows with a text cursor marker
// instead of painting the row. This keeps the document body free of
// filled blocks and remains readable under NO_COLOR.
func applyActivityCursor(line string, isCursor bool) string {
	if isCursor {
		return "> " + line
	}
	return "  " + line
}

// assembleTab joins the header lines with the windowed entry chunks
// and clips the result to width. cursor is the entry index of the
// active row (or -1 for empty-tab placeholders).
func assembleTab(
	headers []string, chunks []entryChunk, width, height, cursor int,
) string {
	avail := max(height-len(headers), 1)
	windowed := windowChunks(chunks, cursor, avail)
	out := make([]string, 0, len(headers)+8)
	out = append(out, headers...)
	for _, ch := range windowed {
		out = append(out, ch.lines...)
	}
	return clipTab(out, width, height)
}

// windowChunks returns the contiguous slice of chunks that includes
// the cursor entry and fits within budget lines. When everything fits,
// the input is returned unchanged. See windowChunkBounds for the
// indices-only variant the scroll indicator uses.
func windowChunks(chunks []entryChunk, cursor, budget int) []entryChunk {
	start, end := windowChunkBounds(chunks, cursor, budget)
	return chunks[start:end]
}

// windowChunkBounds returns the [start, end) entry indices of the
// chunk window that fits within budget lines around the cursor. When
// everything fits, returns [0, n). When it doesn't, the window slides
// so the cursor's chunk is fully visible — preferring to anchor at
// the top until the cursor crosses the budget, then scrolling so the
// cursor sits near the bottom of the viewport. The cursor's own
// chunk is always included even if it alone exceeds the budget —
// preferable to hiding the cursor entirely.
//
// chunks with zero lines (defensive — empty placeholders) are still
// kept so windowing arithmetic doesn't drift.
//
// Extracted from windowChunks so the detail scroll indicator can ask
// "how many entries actually fit?" in entry units (matching the
// renderer's view) instead of comparing entry count to line budget
// directly — see roborev #119 finding 2.
func windowChunkBounds(chunks []entryChunk, cursor, budget int) (int, int) {
	if chunks == nil {
		return 0, 0
	}
	n := len(chunks)
	if n == 0 {
		return 0, 0
	}
	if budget <= 0 {
		return 0, n
	}
	if totalLines(chunks) <= budget {
		return 0, n
	}
	c := cursor
	if c < 0 || c >= n {
		c = 0
	}
	// gosec G602 cannot see that c was clamped to [0, n) above.
	used := len(chunks[c].lines) //nolint:gosec // c was clamped to [0,n)
	start, end := c, c+1
	for start > 0 {
		add := len(chunks[start-1].lines)
		if used+add > budget {
			break
		}
		start--
		used += add
	}
	for end < n {
		add := len(chunks[end].lines)
		if used+add > budget {
			break
		}
		used += add
		end++
	}
	return start, end
}

// totalLines sums the line counts across every chunk.
func totalLines(chunks []entryChunk) int {
	n := 0
	for _, ch := range chunks {
		n += len(ch.lines)
	}
	return n
}

// clipTab truncates lines to width and caps the slice at height. Empty
// input or zero height is an empty render so the layout doesn't shift.
func clipTab(lines []string, width, height int) string {
	if height < 1 {
		return ""
	}
	if len(lines) > height {
		lines = lines[:height]
	}
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		out = append(out, truncate(ln, width))
	}
	return strings.Join(out, "\n")
}

func commentOutgoingLabel(kind string) string {
	switch kind {
	case "reply":
		return "Replies to"
	case "confirm":
		return "Confirms"
	case "refute":
		return "Refutes"
	case "supersede":
		return "Supersedes"
	case "accept_risk":
		return "Accepts risk of"
	default:
		return kind
	}
}

func commentRelationSummaryLines(c CommentEntry, width int) []string {
	kinds := []string{"reply", "confirm", "refute", "supersede", "accept_risk"}
	labels := []string{"Replies", "Confirmations", "Refutations", "Superseding replies", "Accepted risks"}
	counts := make(map[string]int)
	for _, link := range c.Backlinks {
		counts[link.Kind]++
	}
	suffix := ""
	if c.BacklinksTruncated {
		suffix = "+"
	}
	rows := []string{}
	row := ""
	for i, kind := range kinds {
		if counts[kind] == 0 {
			continue
		}
		label := fmt.Sprintf("%s %d%s", labels[i], counts[kind], suffix)
		if row != "" && width > 0 && runewidth.StringWidth(row+" | "+label) > max(width-2, 1) {
			rows = append(rows, wrapDetailRow("  ", row, width)...)
			row = ""
		}
		if row != "" {
			row += " | "
		}
		row += label
	}
	if row != "" {
		rows = append(rows, wrapDetailRow("  ", row, width)...)
	}
	if c.BacklinksTruncated {
		rows = append(rows, wrapDetailRow("  ", "More replies may be available", width)...)
	}
	return rows
}

func commentEvidenceLines(c CommentEntry, width, cursor int) []string {
	links := (detailModel{comments: []CommentEntry{c}}).commentLinks()
	if len(links) == 0 {
		return nil
	}
	index := ((cursor % len(links)) + len(links)) % len(links)
	selected := links[index]
	evidence := []commentref.Link{}
	for _, link := range c.Backlinks {
		if link.Kind == selected.Kind {
			evidence = append(evidence, link)
		}
	}
	if c.Reply != nil && selected.UID == c.Reply.UID {
		evidence = []commentref.Link{selected}
	}
	slices.SortFunc(evidence, compareCommentLinks)
	lines := wrapDetailRow("  ", fmt.Sprintf("evidence %d/%d: %s %s", index+1, len(links), selected.Kind, selected.Handle), width)
	for _, link := range evidence {
		header := commentEvidenceHeader(link)
		if link.UID == selected.UID {
			header = "> " + header
		}
		lines = append(lines, wrapDetailRow("  ", header, width)...)
		if link.TargetEdited {
			lines = append(lines, wrapDetailRow("  ", "Target edited after this reply", width)...)
		}
		body := link.Body
		if body == "" {
			body = "Open the reply to read its text"
		}
		for _, line := range renderMarkdownLines(body, max(width-4, 1)) {
			lines = append(lines, "    "+line)
		}
	}
	return lines
}

// indentLines keeps the cursor gutter at column zero for every depth.
func indentLines(lines []string, depth int) []string {
	prefix := strings.Repeat("  ", depth)
	for i, line := range lines {
		lines[i] = line[:2] + prefix + line[2:]
	}
	return lines
}

func commentEvidenceHeader(link commentref.Link) string {
	actor := authorname.Display(link.Author)
	if contribution := db.CommentDisplayContribution(link.AttributedTeammate, link.Teammate); contribution != "" {
		actor += " / " + contribution
	}
	header := link.Handle + "  " + actor + "  " + formatDocumentTime(link.CreatedAt)
	if link.EditedAt != nil {
		header += "  (edited)"
	}
	if link.Status != "" {
		header += "  (" + link.Status + ")"
	}
	return sanitizeForDisplay(header)
}
