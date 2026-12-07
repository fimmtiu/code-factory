package ui

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"

	"github.com/fimmtiu/code-factory/internal/diff"
	"github.com/fimmtiu/code-factory/internal/models"
	"github.com/fimmtiu/code-factory/internal/ui/theme"
)

// diffLineKind classifies each rendered line for the line-select feature.
type diffLineKind int

const (
	diffLineNonSelectable diffLineKind = iota // blank, filename, "Deleted", hunk header, etc.
	diffLineHunkContent                       // context, added, or removed line inside a hunk
)

// diffLineMeta records per-line metadata produced during rendering. The viewer
// uses this to determine which lines are selectable and which file they belong to.
type diffLineMeta struct {
	kind      diffLineKind
	fileIndex int // index into the files slice (-1 for non-selectable)
	lineNum   int // new-file line number for selectable lines; 0 otherwise
}

// renderedDiff holds the formatted diff output together with the line offsets
// where each file section starts. Computing offsets during rendering avoids
// fragile re-parsing of the output string.
type renderedDiff struct {
	text       string         // the formatted diff output
	fileStarts []int          // line offset where each file's blank-separator line begins
	lineMeta   []diffLineMeta // per-line metadata for the entire rendered output
	matchLines []int          // ascending; visual lines that show a search match
}

// renderContext bundles per-render state that would otherwise be threaded
// through renderDiffResult -> renderHunk as individual parameters. Adding
// a new per-line annotation source (e.g. lint warnings) requires only a
// new field here and a method on this struct, not a signature change to
// every rendering function in the chain.
type renderContext struct {
	paneWidth int
	crMap     map[string][]models.ChangeRequest // "file:line" -> CRs; shared with DiffViewerModel
	meta      []diffLineMeta                    // per-line metadata accumulated during rendering
	fileIndex int                               // current file index during rendering
	fileName  string                            // current file name during rendering

	searchTerm string // highlighted in hunk content; "" for no search
	matchLines []int  // visual lines that show a search match
}

// HasAnnotation returns true if the current file and the given line number
// has a change request annotation. This centralises the "file:line" key
// format in one place instead of scattering fmt.Sprintf calls across the
// hot loop.
func (rc *renderContext) HasAnnotation(lineNum int) bool {
	_, ok := rc.crMap[fmt.Sprintf("%s:%d", rc.fileName, lineNum)]
	return ok
}

// appendMeta appends n metadata entries for the current file with the given
// kind and line number.
func (rc *renderContext) appendMeta(n int, kind diffLineKind, lineNum int) {
	for range n {
		rc.meta = append(rc.meta, diffLineMeta{kind: kind, fileIndex: rc.fileIndex, lineNum: lineNum})
	}
}

// appendContentMeta appends one hunk-content entry for each visual line of a
// content line, and records the lines that show a search match.
func (rc *renderContext) appendContentMeta(matched []bool, lineNum int) {
	for _, hit := range matched {
		if hit {
			rc.matchLines = append(rc.matchLines, len(rc.meta))
		}
		rc.meta = append(rc.meta, diffLineMeta{kind: diffLineHunkContent, fileIndex: rc.fileIndex, lineNum: lineNum})
	}
}

// crEmojiSuffix is the 4-visual-column suffix appended to lines with CRs:
// space + speech balloon (2 cells) + space = 4 columns.
const crEmojiSuffix = " \U0001F4AC "

// styledCREmoji returns the CR emoji suffix rendered with the highlight
// background so the speech balloon stands out instead of blending into the
// terminal default background. The styled string still occupies 4 visual
// columns, so width math that uses crEmojiSuffix stays correct.
func styledCREmoji() string {
	return theme.Current().DiffCREmojiStyle.Render(crEmojiSuffix)
}

// renderDiff produces a formatted diff string from parsed diff files.
// Each file begins with a blank line (including the first file). paneWidth
// controls the full-width background padding for hunk headers and
// added/removed lines.
func renderDiff(files []diff.File, paneWidth int) string {
	return renderDiffResult(files, paneWidth, nil, nil, "").text
}

// renderDiffResult is the full-featured renderer that returns both the
// formatted text and per-file start offsets. collapsed controls per-file
// collapse state; nil means all expanded. crMap maps "file:line" strings
// to change request slices; lines with entries render with a speech
// balloon emoji suffix and wrap 4 columns sooner. searchTerm, when not
// empty, is highlighted wherever it occurs in the text of the changed files.
// File names, hunk headers, and the line-number gutter are not searched.
func renderDiffResult(files []diff.File, paneWidth int, collapsed []bool, crMap map[string][]models.ChangeRequest, searchTerm string) renderedDiff {
	if len(files) == 0 {
		return renderedDiff{}
	}

	var sb strings.Builder
	lineCount := 0 // tracks the current line number in the output
	fileStarts := make([]int, 0, len(files))
	rc := &renderContext{
		paneWidth:  paneWidth,
		crMap:      crMap,
		searchTerm: searchTerm,
	}

	for i, f := range files {
		rc.fileIndex = i
		rc.fileName = f.Name
		isCollapsed := len(collapsed) > i && collapsed[i]
		fileStarts = append(fileStarts, lineCount)
		sb.WriteString("\n") // blank line before each file (including the first)
		rc.appendMeta(1, diffLineNonSelectable, 0)
		lineCount++

		indicator := "▽ "
		if isCollapsed {
			indicator = "▶ "
		}
		sb.WriteString(theme.Current().DiffFileHeaderStyle.Render(indicator + f.Name + ":"))
		sb.WriteString("\n")
		rc.appendMeta(1, diffLineNonSelectable, 0)
		lineCount++

		if isCollapsed {
			continue
		}

		switch f.Type {
		case diff.Binary:
			sb.WriteString("  ")
			sb.WriteString(theme.Current().EmptyStateStyle.Render("(binary stuff)"))
			sb.WriteString("\n")
			rc.appendMeta(1, diffLineNonSelectable, 0)
			lineCount++
		case diff.Delete:
			sb.WriteString("  ")
			sb.WriteString(theme.Current().DiffDeletedMsgStyle.Render("Deleted"))
			sb.WriteString("\n")
			rc.appendMeta(1, diffLineNonSelectable, 0)
			lineCount++
		case diff.Rename:
			sb.WriteString("  ")
			sb.WriteString(theme.Current().DiffRenamedMsgStyle.Render("Renamed to "))
			sb.WriteString(f.RenameTo)
			sb.WriteString("\n")
			rc.appendMeta(1, diffLineNonSelectable, 0)
			lineCount++
			for _, h := range f.Hunks {
				lineCount += renderHunk(&sb, h, rc)
			}
		default:
			// Normal and New files: render hunks.
			for _, h := range f.Hunks {
				lineCount += renderHunk(&sb, h, rc)
			}
		}
	}

	// Trim the trailing newline so callers get clean output.
	return renderedDiff{
		text:       strings.TrimRight(sb.String(), "\n"),
		fileStarts: fileStarts,
		lineMeta:   rc.meta,
		matchLines: rc.matchLines,
	}
}

// renderHunk renders a single hunk: the @@ header followed by content lines.
// It returns the number of lines written and appends per-line metadata to rc.
func renderHunk(sb *strings.Builder, h diff.Hunk, rc *renderContext) int {
	lines := 0

	// Hunk header.
	header := "@@"
	if h.Context != "" {
		header += " " + h.Context
	}
	styled, n, _ := padToWidth(theme.Current().DiffHunkHeaderStyle, header, rc.paneWidth, nil)
	sb.WriteString(styled)
	sb.WriteString("\n")
	rc.appendMeta(n, diffLineNonSelectable, 0)
	lines += n

	// Determine the line-number column width from the max line number in this hunk.
	maxLineNum := h.NewStart + h.NewCount
	numWidth := digitCount(maxLineNum)

	lineNum := h.NewStart
	for _, line := range h.Lines {
		text := expandTabs(line.Content)
		hasCR := rc.HasAnnotation(lineNum)
		switch line.Type {
		case diff.LineRemoved:
			// Blank line-number space, then content with pink background.
			prefix := strings.Repeat(" ", numWidth) + " "
			matched := writeStyledLine(sb, theme.Current().DiffRemovedStyle, prefix+text, rc.paneWidth, hasCR, rc.spans(prefix, text))
			rc.appendContentMeta(matched, lineNum)
			lines += len(matched)
		case diff.LineAdded:
			// Line number on the left, then content with green background.
			prefix := fmt.Sprintf("%*d ", numWidth, lineNum)
			matched := writeStyledLine(sb, theme.Current().DiffAddedStyle, prefix+text, rc.paneWidth, hasCR, rc.spans(prefix, text))
			rc.appendContentMeta(matched, lineNum)
			lines += len(matched)
			lineNum++
		case diff.LineContext:
			// Line number on the left, plain text (no background).
			prefix := fmt.Sprintf("%*d ", numWidth, lineNum)
			content := prefix + text
			if hasCR {
				content = truncateToWidth(content, rc.paneWidth-4)
			}
			// Context lines have no background, so they are written as they
			// are, apart from any search highlights.
			hit := false
			if spans := rc.spans(prefix, text); spans != nil {
				content, hit = renderSpans(plainStyle, content, spans, 0)
			}
			sb.WriteString(content)
			if hasCR {
				sb.WriteString(styledCREmoji())
			}
			rc.appendContentMeta([]bool{hit}, lineNum)
			lines++
			lineNum++
		}
		sb.WriteString("\n")
	}
	return lines
}

// writeStyledLine writes a padded, styled content line to sb, appending the CR
// emoji suffix when hasCR is true. spans are the search matches in content.
// It returns one entry for each visual line written, true where a match shows.
func writeStyledLine(sb *strings.Builder, style lipgloss.Style, content string, paneWidth int, hasCR bool, spans [][2]int) []bool {
	if hasCR {
		styled, n, matched := padToWidth(style, content, paneWidth-4, spans)
		sb.WriteString(appendCREmojiToStyled(styled, n))
		return matched
	}
	styled, _, matched := padToWidth(style, content, paneWidth, spans)
	sb.WriteString(styled)
	return matched
}

// appendCREmojiToStyled appends the CR emoji suffix to a styled line.
// For single-line output (n == 1), the emoji is appended directly.
// For multi-line (wrapped) output, the emoji is appended to the first line
// and 4 spaces are appended to subsequent lines so all visual lines have
// the same total width.
func appendCREmojiToStyled(styled string, n int) string {
	if n == 1 {
		return styled + styledCREmoji()
	}
	parts := strings.Split(styled, "\n")
	parts[0] += styledCREmoji()
	for i := 1; i < len(parts); i++ {
		parts[i] += "    "
	}
	return strings.Join(parts, "\n")
}

// truncateToWidth truncates text to fit within maxWidth visual columns.
func truncateToWidth(text string, maxWidth int) string {
	if maxWidth <= 0 {
		return ""
	}
	if lipgloss.Width(text) <= maxWidth {
		return text
	}
	runes := []rune(text)
	for i := len(runes); i > 0; i-- {
		if lipgloss.Width(string(runes[:i])) <= maxWidth {
			return string(runes[:i])
		}
	}
	return ""
}

// padToWidth pads text with spaces to fill paneWidth, then applies the style.
// If the text is wider than paneWidth, it wraps into multiple lines so that
// background colours extend to the full pane width on every visual line.
// spans are search-match rune ranges over text, and can be nil. Returns the
// styled text, the number of visual lines it occupies, and which of those
// lines show a match.
func padToWidth(style lipgloss.Style, text string, paneWidth int, spans [][2]int) (string, int, []bool) {
	if paneWidth <= 0 {
		styled, hit := renderSpans(style, text, spans, 0)
		return styled, 1, []bool{hit}
	}
	textWidth := lipgloss.Width(text)
	if textWidth <= paneWidth {
		if textWidth < paneWidth {
			text += strings.Repeat(" ", paneWidth-textWidth)
		}
		styled, hit := renderSpans(style, text, spans, 0)
		return styled, 1, []bool{hit}
	}
	// Text is wider than the pane: wrap into multiple lines, each padded
	// to paneWidth, so the background colour fills every visual line.
	var parts []string
	var matched []bool
	runes := []rune(text)
	// offset is where the current chunk starts in text, so that a match that
	// the wrap splits is highlighted on both lines.
	offset := 0
	for len(runes) > 0 {
		end := 0
		for end < len(runes) {
			if lipgloss.Width(string(runes[:end+1])) > paneWidth {
				break
			}
			end++
		}
		if end == 0 {
			end = 1 // at least one rune per line
		}
		chunk := string(runes[:end])
		runes = runes[end:]
		if w := lipgloss.Width(chunk); w < paneWidth {
			chunk += strings.Repeat(" ", paneWidth-w)
		}
		styled, hit := renderSpans(style, chunk, spans, offset)
		parts = append(parts, styled)
		matched = append(matched, hit)
		offset += end
	}
	return strings.Join(parts, "\n"), len(parts), matched
}

// plainStyle renders the unmatched parts of a context line that has a match.
var plainStyle = lipgloss.NewStyle()

// spans returns the search matches in one content line as rune ranges over
// prefix+text. Only text is searched, so the line-number gutter never matches.
func (rc *renderContext) spans(prefix, text string) [][2]int {
	if rc.searchTerm == "" {
		return nil
	}
	return offsetSpans(matchSpans(text, rc.searchTerm), utf8.RuneCountInString(prefix))
}

// matchSpans returns the non-overlapping [start, end) rune ranges where term
// occurs in text, in ascending order. The match is case-sensitive.
func matchSpans(text, term string) [][2]int {
	if term == "" {
		return nil
	}
	termLen := utf8.RuneCountInString(term)

	var spans [][2]int
	runePos, bytePos := 0, 0
	for bytePos < len(text) {
		i := strings.Index(text[bytePos:], term)
		if i < 0 {
			break
		}
		runePos += utf8.RuneCountInString(text[bytePos : bytePos+i])
		spans = append(spans, [2]int{runePos, runePos + termLen})
		runePos += termLen
		bytePos += i + len(term)
	}
	return spans
}

func offsetSpans(spans [][2]int, by int) [][2]int {
	for i := range spans {
		spans[i][0] += by
		spans[i][1] += by
	}
	return spans
}

// renderSpans renders chunk in style, with the parts that fall inside spans
// in the search-match style. offset is where chunk starts in the text that
// the spans were measured against. It reports whether any match shows in
// chunk.
func renderSpans(style lipgloss.Style, chunk string, spans [][2]int, offset int) (string, bool) {
	if len(spans) == 0 {
		return style.Render(chunk), false
	}

	runes := []rune(chunk)
	end := offset + len(runes)
	var sb strings.Builder
	hit := false
	pos := offset
	for _, span := range spans {
		if span[1] <= pos {
			continue
		}
		if span[0] >= end {
			break
		}
		lo, hi := max(span[0], pos), min(span[1], end)
		if lo > pos {
			sb.WriteString(style.Render(string(runes[pos-offset : lo-offset])))
		}
		sb.WriteString(theme.Current().DiffSearchMatchStyle.Render(string(runes[lo-offset : hi-offset])))
		hit = true
		pos = hi
	}
	if pos < end {
		sb.WriteString(style.Render(string(runes[pos-offset:])))
	}
	return sb.String(), hit
}

// digitCount returns the number of decimal digits in n.
func digitCount(n int) int {
	if n <= 0 {
		return 1
	}
	count := 0
	for n > 0 {
		count++
		n /= 10
	}
	return count
}

// expandTabs replaces tab characters with spaces. Terminals render tabs at
// variable widths, but lipgloss.Width counts each tab as 1 column, so styled
// lines padded to the pane width overshoot and wrap. Using fixed 4-space tabs
// keeps the width calculation and the terminal rendering in agreement.
func expandTabs(s string) string {
	return strings.ReplaceAll(s, "\t", "    ")
}

// fileNamesFromDiff returns ordered file names from the parsed diff.
func fileNamesFromDiff(files []diff.File) []string {
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.Name
	}
	return names
}
