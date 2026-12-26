package notionsync

import (
	"regexp"
	"strings"
)

// Notion signs the address of an uploaded file again on each read, which
// changes the values of the signing parameters and nothing else.
var (
	signedFileAddress = regexp.MustCompile(`(?i)https://[^\s<>"?]+\?(?:[^\s<>"')\]#]*[&;])?x-amz-signature=[^\s<>"')\]#]*`)
	signingValue      = regexp.MustCompile(`(?i)([?&;]x-amz-(?:algorithm|credential|date|expires|security-token|signature|signedheaders)=)[^&]*`)
)

// sameMarkdown reports whether two reads of a page have the same content.
func sameMarkdown(previous, current string) bool {
	return previous == current || withoutSigningValues(previous) == withoutSigningValues(current)
}

// withoutSigningValues keeps the parameter names, so that a signed address
// still differs from an unsigned one.
func withoutSigningValues(markdown string) string {
	return signedFileAddress.ReplaceAllStringFunc(markdown, func(address string) string {
		return signingValue.ReplaceAllString(address, "$1")
	})
}

var markdownListItem = regexp.MustCompile(`^(?:[-*+]|\d+[.)])\s`)

// separateBlocks puts an empty line between top-level blocks. Notion's enhanced
// Markdown ends each block with one newline and indents its children, so other
// Markdown readers would join a paragraph to the quote or list item above it.
func separateBlocks(markdown string) string {
	var out strings.Builder
	literalEnd := "" // closes the code, equation, or table block being copied
	previous, previousList := "", false
	for i, line := range strings.Split(markdown, "\n") {
		if i > 0 {
			out.WriteByte('\n')
		}
		text := strings.TrimSpace(line)
		if literalEnd != "" {
			if closesLiteral(text, literalEnd) {
				literalEnd = ""
			}
		} else {
			if text != "" && line[0] != '\t' && line[0] != ' ' {
				list := markdownListItem.MatchString(line)
				if previous != "" && (!list || !previousList) {
					out.WriteByte('\n')
				}
				previousList = list
			}
			literalEnd = opensLiteral(text)
		}
		out.WriteString(line)
		previous = text
	}
	return out.String()
}

func opensLiteral(text string) string {
	info := strings.TrimLeft(text, "`")
	fence := text[:len(text)-len(info)]
	switch {
	case len(fence) >= 3 && !strings.Contains(info, "`"):
		return fence
	case text == "$$":
		return text
	case (strings.HasPrefix(text, "<table>") || strings.HasPrefix(text, "<table ")) && !strings.Contains(text, "</table>"):
		return "</table>"
	}
	return ""
}

func closesLiteral(text, end string) bool {
	if end[0] == '`' {
		return strings.HasPrefix(text, end) && strings.Trim(text, "`") == ""
	}
	return strings.Contains(text, end)
}
