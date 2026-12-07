package ui

import (
	"fmt"
	"os/exec"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/fimmtiu/code-factory/internal/db"
	"github.com/fimmtiu/code-factory/internal/git"
	"github.com/fimmtiu/code-factory/internal/models"
	"github.com/fimmtiu/code-factory/internal/storage"
	"github.com/fimmtiu/code-factory/internal/ui/theme"
	"github.com/fimmtiu/code-factory/internal/util"
)

// maxCommits is the maximum number of commits shown in the selector.
const maxCommits = 100

// statusBarHeight is the number of content lines in the selector status bar.
const statusBarHeight = 1

// statusBarBorderHeight is the top border line of the status bar, which
// replaces the old horizontal separator between the status bar and panes.
const statusBarBorderHeight = 1

// ── Data types ───────────────────────────────────────────────────────────────

// commitRow represents one row in the commit list. If separator is true, the
// row is a non-selectable divider above the fork-point commit (same pattern
// as the CommandView separator between status groups).
type commitRow struct {
	commit    git.CommitEntry
	separator bool
}

// ── Messages ─────────────────────────────────────────────────────────────────

// diffCommitListMsg carries the result of the async commit-list fetch.
type diffCommitListMsg struct {
	commits      []git.CommitEntry
	forkPointIdx int    // index into commits of the fork-point commit, or -1
	hasUncommit  bool   // true if there are uncommitted changes
	errMsg       string // non-empty when the commit list could not be fetched
}

// diffShowStatMsg carries the git show --stat output for a commit.
type diffShowStatMsg struct {
	hash   string
	output string
}

// crMapLoadedMsg carries the result of the async CR-map fetch.
type crMapLoadedMsg struct {
	crMap map[string][]models.ChangeRequest
}

// switchToDiffViewerMsg is sent when the user presses Tab/Enter to view the diff.
// DiffView.Update handles this by kicking off an async diff fetch; the result
// arrives as diffContentMsg which activates the viewer screen.
type switchToDiffViewerMsg struct {
	startCommit git.CommitEntry
	endCommit   git.CommitEntry
}

// ── DiffView ─────────────────────────────────────────────────────────────────

// DiffView implements the Diffs view (F5). It has two sub-screens:
// a commit selector (two-pane layout) and a diff viewer (scrollable diff).
// When viewer is non-nil, the viewer sub-screen is shown; otherwise, the
// commit selector is shown.
type DiffView struct {
	width  int
	height int

	// Database reference for loading change requests.
	database *db.DB

	// Ticket context
	identifier   string
	phase        string
	isProject    bool
	worktreePath string // resolved once from identifier; empty until set

	// Change request map: keyed by CodeLocation ("file:line") for the current ticket.
	// Multiple CRs may share the same location; the slice preserves all of them.
	crMap map[string][]models.ChangeRequest

	// Commit data
	rows []commitRow

	// Selection state: cursor is the actively-moving end of the selection (tracked
	// by clampScroll and highlighted by renderCommitRow). anchor is the fixed end
	// of a range selection. For single selection, they are equal.
	cursor int
	anchor int
	offset int // first visible row in the commit list

	// Right pane: cached git show --stat output
	statOutput string
	statHash   string // hash for which statOutput was fetched

	// errorMsg holds a brief error message displayed in the view.
	errorMsg string

	// viewer is non-nil when the diff viewer sub-screen is active.
	viewer          *DiffViewerModel
	viewerStartHash string // oldest commit hash in the viewed range
	viewerEndHash   string // newest commit hash in the viewed range
}

// NewDiffView creates an empty DiffView with the given database reference.
func NewDiffView(database *db.DB) DiffView {
	return DiffView{database: database}
}

// Init returns nil; the view loads data when a ticket is set.
func (v DiffView) Init() tea.Cmd {
	return nil
}

// resetForTicket prepares the DiffView to display a new ticket's commits.
// It resets selection state and resolves the worktree path. The caller should
// check errorMsg after calling; if empty, worktreePath is valid.
func (v *DiffView) resetForTicket(identifier, phase string, isProject bool, worktreePath string, err error) {
	v.identifier = identifier
	v.phase = phase
	v.isProject = isProject
	v.cursor = 0
	v.anchor = 0
	v.offset = 0
	v.rows = nil
	v.statOutput = ""
	v.statHash = ""
	v.viewer = nil
	v.crMap = nil
	if err != nil {
		v.errorMsg = fmt.Sprintf("worktree error: %s", err)
		v.worktreePath = ""
	} else {
		v.errorMsg = ""
		v.worktreePath = worktreePath
	}
}

// ── Row building ─────────────────────────────────────────────────────────────

// buildCommitRows converts a commit list into rows, inserting a separator
// above the fork-point commit and prepending an uncommitted-changes pseudo-commit.
func buildCommitRows(commits []git.CommitEntry, forkPointIdx int, hasUncommit bool) []commitRow {
	var rows []commitRow

	if hasUncommit {
		rows = append(rows, commitRow{
			commit: git.CommitEntry{Hash: git.UncommittedHash, Message: "Uncommitted changes"},
		})
	}

	for i, c := range commits {
		if i == forkPointIdx {
			rows = append(rows, commitRow{separator: true})
		}
		rows = append(rows, commitRow{commit: c})
	}

	return rows
}

// ── Label rendering ──────────────────────────────────────────────────────────

// renderCommitLabel returns "<4-char hash> <message>" as plain text.
// Hash styling is applied later by renderCommitRow for unselected rows.
func renderCommitLabel(c git.CommitEntry) string {
	h := c.Hash
	if h != git.UncommittedHash {
		if len(h) > 4 {
			h = h[:4]
		}
	}
	return h + " " + c.Message
}

// ── Dimension helpers ────────────────────────────────────────────────────────

// leftPaneWidth returns the width of the commit list pane (~1/3 of terminal).
func (v DiffView) leftPaneWidth() int {
	w := v.width / 3
	if w < 10 {
		w = 10
	}
	return w
}

// rightPaneWidth returns the width of the stat preview pane (~2/3 of terminal).
func (v DiffView) rightPaneWidth() int {
	w := v.width - v.leftPaneWidth()
	if w < 10 {
		w = 10
	}
	return w
}

// commitListHeight returns the number of visible rows in the commit list body.
func (v DiffView) commitListHeight() int {
	h := v.height - chromeHeight - statusBarHeight - statusBarBorderHeight - viewBorderOverhead
	if h < 1 {
		h = 1
	}
	return h
}

// viewerPaneHeight returns the content-pane height available to the viewer,
// after accounting for the app chrome, viewer status bar, and separator.
func (v DiffView) viewerPaneHeight() int {
	h := v.height - chromeHeight - viewerStatusBarHeight - statusBarBorderHeight - viewBorderOverhead
	if h < 1 {
		h = 1
	}
	return h
}

// ── Selection helpers ────────────────────────────────────────────────────────

// selectedCount returns the number of non-separator commits in the selection range.
func (v DiffView) selectedCount() int {
	lo, hi := v.selectionRange()
	count := 0
	for i := lo; i <= hi; i++ {
		if i < len(v.rows) && !v.rows[i].separator {
			count++
		}
	}
	return count
}

// selectionRange returns (lo, hi) row indices for the current selection,
// with lo <= hi regardless of which direction the range was extended.
func (v DiffView) selectionRange() (int, int) {
	lo, hi := v.anchor, v.cursor
	if lo > hi {
		lo, hi = hi, lo
	}
	return lo, hi
}

// currentCommit returns the commit at the cursor position, used for stat display.
func (v DiffView) currentCommit() *git.CommitEntry {
	if v.cursor < 0 || v.cursor >= len(v.rows) || v.rows[v.cursor].separator {
		return nil
	}
	return &v.rows[v.cursor].commit
}

// ── Navigation ───────────────────────────────────────────────────────────────

// nextSelectableRow returns the next non-separator row index from `from` in the
// given direction (+1 for down, -1 for up). Returns -1 if no selectable row exists.
func (v *DiffView) nextSelectableRow(from, direction int) int {
	next := from + direction
	for next >= 0 && next < len(v.rows) && v.rows[next].separator {
		next += direction
	}
	if next < 0 || next >= len(v.rows) {
		return -1
	}
	return next
}

// advanceCursor moves a cursor index n steps in the given direction, skipping separators.
func (v *DiffView) advanceCursor(cursor int, n, direction int) int {
	for i := 0; i < n; i++ {
		next := v.nextSelectableRow(cursor, direction)
		if next == -1 {
			break
		}
		cursor = next
	}
	return cursor
}

// moveDown moves the single selection down by n steps, skipping separators.
// Both cursor and anchor move together.
func (v *DiffView) moveDown(n int) {
	if len(v.rows) == 0 {
		return
	}
	v.cursor = v.advanceCursor(v.cursor, n, 1)
	v.anchor = v.cursor
	v.clampScroll()
}

// moveUp moves the single selection up by n steps, skipping separators.
// Both cursor and anchor move together.
func (v *DiffView) moveUp(n int) {
	if len(v.rows) == 0 {
		return
	}
	v.cursor = v.advanceCursor(v.cursor, n, -1)
	v.anchor = v.cursor
	v.clampScroll()
}

// extendRangeDown moves cursor downward (older) while leaving anchor fixed.
func (v *DiffView) extendRangeDown(n int) {
	if len(v.rows) == 0 {
		return
	}
	v.cursor = v.advanceCursor(v.cursor, n, 1)
	v.clampScroll()
}

// extendRangeUp moves cursor upward (newer) while leaving anchor fixed.
func (v *DiffView) extendRangeUp(n int) {
	if len(v.rows) == 0 {
		return
	}
	v.cursor = v.advanceCursor(v.cursor, n, -1)
	v.clampScroll()
}

// clampScroll ensures the cursor is visible in the list.
func (v *DiffView) clampScroll() {
	h := v.commitListHeight()
	if h <= 0 || len(v.rows) == 0 {
		v.offset = 0
		return
	}
	// The visible cursor position.
	if v.cursor < v.offset {
		v.offset = v.cursor
	}
	if v.cursor >= v.offset+h {
		v.offset = v.cursor - h + 1
	}
	maxOffset := len(v.rows) - h
	if maxOffset < 0 {
		maxOffset = 0
	}
	if v.offset > maxOffset {
		v.offset = maxOffset
	}
	if v.offset < 0 {
		v.offset = 0
	}
}

// clampSelected ensures cursor and anchor are valid after a data refresh.
func (v *DiffView) clampSelected() {
	if len(v.rows) == 0 {
		v.cursor = 0
		v.anchor = 0
		return
	}
	if v.cursor >= len(v.rows) {
		v.cursor = len(v.rows) - 1
	}
	if v.cursor < 0 {
		v.cursor = 0
	}
	if v.anchor >= len(v.rows) {
		v.anchor = len(v.rows) - 1
	}
	if v.anchor < 0 {
		v.anchor = 0
	}
	// Skip separators.
	for v.cursor < len(v.rows) && v.rows[v.cursor].separator {
		v.cursor++
	}
	if v.cursor >= len(v.rows) {
		v.cursor = len(v.rows) - 1
		for v.cursor >= 0 && v.rows[v.cursor].separator {
			v.cursor--
		}
	}
	if v.cursor < 0 {
		v.cursor = 0
	}
	v.anchor = v.cursor
}

// ── Commands ─────────────────────────────────────────────────────────────────

// resolveForkPoint locates the separator's fork-point index by comparing HEAD
// against the branch the ticket was actually stacked on. It mirrors how the
// ticket was built, in priority order:
//
//  1. The explicitly recorded ParentBranch, if any.
//  2. The branches of the ticket's dependencies — walking up to the nearest
//     ancestor branch that still exists, since a dependency's leaf branch is
//     deleted once merged into its group. Among the dependencies, the fork
//     point nearest HEAD wins (that's the branch we're stacked directly on).
//  3. The identifier-hierarchy parent (e.g. "proj/ticket" → "proj").
//  4. The repository's default branch (main/master).
//
// Earlier tiers that don't yield a fork point fall through to later ones, so a
// stale ParentBranch or a dependency whose branch is gone never strands the
// separator. Returns -1 if no base could be matched.
func resolveForkPoint(database *db.DB, commits []git.CommitEntry, worktreePath, identifier string) int {
	var wu *models.WorkUnit
	if database != nil {
		wu, _ = database.GetTicket(identifier)
	}

	if wu != nil {
		// Tier 1: explicitly recorded parent branch.
		if wu.ParentBranch != "" {
			if idx := matchForkPoint(commits, worktreePath, wu.ParentBranch); idx >= 0 {
				return idx
			}
		}

		// Tier 2: dependency branches, nearest fork point to HEAD.
		best := -1
		for _, dep := range wu.Dependencies {
			branch := nearestExistingBranch(worktreePath, dep)
			if branch == "" {
				continue
			}
			if idx := matchForkPoint(commits, worktreePath, branch); idx >= 0 && (best == -1 || idx < best) {
				best = idx
			}
		}
		if best >= 0 {
			return best
		}
	}

	// Tier 3: identifier-hierarchy parent.
	if parent, ok := models.ParentIdentifierOf(identifier); ok {
		branch := strings.ReplaceAll(parent, "/", "_")
		if idx := matchForkPoint(commits, worktreePath, branch); idx >= 0 {
			return idx
		}
	}

	// Tier 4: repository default branch.
	return matchForkPoint(commits, worktreePath, git.DetectDefaultBranch(worktreePath))
}

// nearestExistingBranch maps a work-unit identifier to a branch name, walking up
// the identifier hierarchy until it finds a branch that still exists. This
// handles dependencies whose own leaf branch has been deleted after being merged
// into its parent group's branch (which retains the merged commit). Returns ""
// if no branch in the chain exists.
func nearestExistingBranch(worktreePath, identifier string) string {
	for id := identifier; ; {
		branch := strings.ReplaceAll(id, "/", "_")
		if git.BranchExists(worktreePath, branch) {
			return branch
		}
		parent, ok := models.ParentIdentifierOf(id)
		if !ok {
			return ""
		}
		id = parent
	}
}

// fetchCommitsCmd fetches the commit list and fork point asynchronously.
func fetchCommitsCmd(database *db.DB, worktreePath, identifier string) tea.Cmd {
	return func() tea.Msg {
		commits, err := git.FetchCommitList(worktreePath, maxCommits)
		if err != nil {
			return diffCommitListMsg{forkPointIdx: -1, errMsg: err.Error()}
		}

		forkPointIdx := resolveForkPoint(database, commits, worktreePath, identifier)

		hasUncommit, _ := git.HasUncommittedChanges(worktreePath)

		return diffCommitListMsg{
			commits:      commits,
			forkPointIdx: forkPointIdx,
			hasUncommit:  hasUncommit,
		}
	}
}

// matchForkPoint finds the index in commits that matches the fork point of
// the given branch, or -1 if not found. If the fork point is a merge commit
// (absent from the --no-merges commit list), it falls back to the nearest
// non-merge ancestor of the fork point.
func matchForkPoint(commits []git.CommitEntry, worktreePath, defaultBranch string) int {
	forkHash, err := git.FetchForkPoint(worktreePath, defaultBranch)
	if err != nil || forkHash == "" {
		return -1
	}
	for i, c := range commits {
		if c.Hash == forkHash {
			return i
		}
	}
	// Fork point may be a merge commit filtered out by --no-merges.
	// Fall back to the nearest non-merge ancestor.
	fallback, err := git.FirstNonMergeAncestor(worktreePath, forkHash)
	if err != nil || fallback == "" {
		return -1
	}
	for i, c := range commits {
		if c.Hash == fallback {
			return i
		}
	}
	return -1
}

// fetchShowStatCmd fetches `git show --stat` output for a commit.
func fetchShowStatCmd(worktreePath, hash string) tea.Cmd {
	return func() tea.Msg {
		out, err := git.FetchShowStat(worktreePath, hash)
		if err != nil {
			if hash == git.UncommittedHash {
				return diffShowStatMsg{hash: hash, output: "(no changes)"}
			}
			return diffShowStatMsg{hash: hash, output: "(error)"}
		}
		return diffShowStatMsg{hash: hash, output: out}
	}
}

// ── Update ───────────────────────────────────────────────────────────────────

func (v DiffView) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		v.width = msg.Width
		v.height = msg.Height
		v.clampScroll()
		if v.viewer != nil {
			v.viewer.setSize(v.width, v.viewerPaneHeight())
		}
		return v, nil

	case openDiffViewMsg:
		wp, err := storage.WorktreePathForIdentifier(msg.identifier)
		v.resetForTicket(msg.identifier, msg.phase, msg.isProject, wp, err)
		if err != nil {
			return v, nil
		}
		return v, tea.Batch(
			fetchCommitsCmd(v.database, wp, msg.identifier),
			fetchCRMapCmd(v.database, msg.identifier),
		)

	case diffCommitListMsg:
		if msg.errMsg != "" {
			v.errorMsg = fmt.Sprintf("git error: %s", msg.errMsg)
			return v, nil
		}
		v.errorMsg = ""
		v.rows = buildCommitRows(msg.commits, msg.forkPointIdx, msg.hasUncommit)
		v.clampSelected()
		v.clampScroll()
		// Fetch stat for the initial selection.
		return v, v.fetchStatForCurrent()

	case crMapLoadedMsg:
		v.crMap = msg.crMap
		if v.viewer != nil {
			v.viewer.crMap = msg.crMap
			v.viewer.rerender()
		}
		return v, nil

	case crSavedMsg:
		// A CR was created or edited elsewhere. Refresh the cached crMap
		// so the diff viewer shows/updates its emoji indicators.
		if msg.errMsg != "" || v.database == nil || v.identifier == "" {
			return v, nil
		}
		return v, fetchCRMapCmd(v.database, v.identifier)

	case diffShowStatMsg:
		v.statHash = msg.hash
		v.statOutput = msg.output
		return v, nil

	case switchToDiffViewerMsg:
		// Kick off an async diff fetch for the selected range.
		if v.worktreePath == "" {
			return v, nil
		}
		v.viewerStartHash = msg.startCommit.Hash
		v.viewerEndHash = msg.endCommit.Hash
		return v, fetchDiffCmd(v.worktreePath, msg.startCommit, msg.endCommit)

	case diffContentMsg:
		v.viewer = newDiffViewerModel(msg.files, v.width, v.viewerPaneHeight(), v.crMap)
		return v, nil

	case tea.KeyMsg:
		// T and E work on both screens, except while the user types into
		// the search box.
		if v.viewer == nil || !v.viewer.searchEditing {
			switch msg.String() {
			case "t", "T":
				return v.openTerminal()
			case "e", "E":
				return v.openEditorNonblocking()
			}
		}

		if v.viewer != nil {
			// R opens change request dialog in line select mode.
			if v.viewer.lineSelectMode && (msg.String() == "r" || msg.String() == "R") {
				return v.openEditChangeRequestDialog()
			}
			// Enter opens view change request dialog in line select mode.
			if v.viewer.lineSelectMode && msg.String() == "enter" {
				if cmd := v.openViewChangeRequestDialog(); cmd != nil {
					return v, cmd
				}
			}
			if isViewerExitKey(v.viewer, msg) {
				v.viewer = nil
				return v, nil
			}
			v.viewer.Update(msg)
			return v, nil
		}
		return v.handleKey(msg)
	}

	return v, nil
}

func (v DiffView) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	prevCursor := v.cursor
	prevAnchor := v.anchor

	switch msg.String() {
	case "up":
		v.moveUp(1)
	case "down":
		v.moveDown(1)
	case "pgup":
		v.moveUp(v.commitListHeight())
	case "pgdown":
		v.moveDown(v.commitListHeight())
	case "shift+down":
		v.extendRangeDown(1)
	case "shift+up":
		v.extendRangeUp(1)
	case "tab", "enter":
		return v.switchToDiffViewer()
	default:
		return v, nil
	}

	// If either end of the selection changed, refresh the stat.
	if v.cursor != prevCursor || v.anchor != prevAnchor {
		return v, v.fetchStatForCurrent()
	}
	return v, nil
}

// fetchStatForCurrent returns a command to fetch the stat for the current commit.
func (v DiffView) fetchStatForCurrent() tea.Cmd {
	c := v.currentCommit()
	if c == nil || v.worktreePath == "" {
		return nil
	}
	if c.Hash == v.statHash {
		return nil // already cached
	}
	return fetchShowStatCmd(v.worktreePath, c.Hash)
}

func (v DiffView) openTerminal() (tea.Model, tea.Cmd) {
	if v.worktreePath == "" {
		return v, nil
	}
	return v, openTerminalCmd(v.worktreePath)
}

// fetchCRMapCmd returns a tea.Cmd that asynchronously loads open change
// requests for the given identifier from the database and delivers the
// result as a crMapLoadedMsg. If the database is nil or the lookup fails,
// the message carries an empty map.
func fetchCRMapCmd(database *db.DB, identifier string) tea.Cmd {
	return func() tea.Msg {
		if database == nil {
			return crMapLoadedMsg{crMap: make(map[string][]models.ChangeRequest)}
		}
		crs, err := database.OpenChangeRequests(identifier)
		if err != nil {
			return crMapLoadedMsg{crMap: make(map[string][]models.ChangeRequest)}
		}
		crMap := make(map[string][]models.ChangeRequest, len(crs))
		for _, cr := range crs {
			crMap[cr.CodeLocation] = append(crMap[cr.CodeLocation], cr)
		}
		return crMapLoadedMsg{crMap: crMap}
	}
}

func (v DiffView) openEditChangeRequestDialog() (tea.Model, tea.Cmd) {
	if v.viewer == nil || v.worktreePath == "" {
		return v, nil
	}
	fileName, lineNum, context := v.viewer.selectedLineInfo()
	if fileName == "" {
		return v, nil
	}
	loc := crLocation{
		identifier:   v.identifier,
		fileName:     fileName,
		lineNum:      lineNum,
		context:      context,
		worktreePath: v.worktreePath,
	}
	return v, func() tea.Msg {
		return openEditChangeRequestDialogMsg{location: loc}
	}
}

// openViewChangeRequestDialog returns a tea.Cmd that sends an
// openViewChangeRequestDialogMsg for the change request at the currently
// selected diff line. Returns nil if no viewer is active, no line is
// selected, or the selected line has no associated change request,
// allowing the Enter key to fall through to the viewer's default handler.
func (v DiffView) openViewChangeRequestDialog() tea.Cmd {
	if v.viewer == nil || v.worktreePath == "" {
		return nil
	}
	fileName, lineNum, _ := v.viewer.selectedLineInfo()
	if fileName == "" {
		return nil
	}
	key := fmt.Sprintf("%s:%d", fileName, lineNum)
	crs := v.crMap[key]
	if len(crs) == 0 {
		return nil
	}
	identifier := v.identifier
	worktreePath := v.worktreePath
	return func() tea.Msg {
		return openViewChangeRequestDialogMsg{
			cr:           crs[0],
			identifier:   identifier,
			worktreePath: worktreePath,
		}
	}
}

func (v DiffView) openEditorNonblocking() (tea.Model, tea.Cmd) {
	if v.worktreePath == "" {
		return v, nil
	}
	_ = exec.Command(util.NonblockingEditorCommand(), v.worktreePath).Start()
	return v, nil
}

func (v DiffView) switchToDiffViewer() (tea.Model, tea.Cmd) {
	lo, hi := v.selectionRange()
	if lo < 0 || hi >= len(v.rows) {
		return v, nil
	}
	// Find the actual commit entries at the range boundaries.
	var startC, endC git.CommitEntry
	for i := lo; i <= hi; i++ {
		if !v.rows[i].separator {
			endC = v.rows[i].commit
			break
		}
	}
	for i := hi; i >= lo; i-- {
		if !v.rows[i].separator {
			startC = v.rows[i].commit
			break
		}
	}
	// Guard: if no non-separator commits were found, do nothing.
	if startC.Hash == "" || endC.Hash == "" {
		return v, nil
	}
	return v, func() tea.Msg {
		return switchToDiffViewerMsg{startCommit: startC, endCommit: endC}
	}
}

// ── View ─────────────────────────────────────────────────────────────────────

func (v DiffView) View() string {
	if v.viewer != nil {
		innerW := v.width - viewBorderOverhead
		statusBar := renderViewerStatusBar(innerW, v.identifier, v.phase, v.isProject, v.viewerStartHash, v.viewerEndHash, v.viewer)
		styledBar := theme.Current().DiffStatusBarStyle.Width(innerW).Render(statusBar)
		pane := connectPaneTop(v.viewer.renderPane(), true, true)
		return lipgloss.JoinVertical(lipgloss.Left, styledBar, pane)
	}

	if v.identifier == "" {
		paneW := v.width - viewBorderOverhead
		h := v.height - chromeHeight - viewBorderOverhead
		if h < 1 {
			h = 1
		}
		return theme.Current().ViewPaneStyle.Width(paneW).Height(h).
			Render(lipgloss.Place(paneW, h, lipgloss.Center, lipgloss.Center,
				theme.Current().EmptyStateStyle.Render("No ticket selected")))
	}

	innerW := v.width - viewBorderOverhead
	statusBar := v.renderStatusBar(innerW)
	styledBar := theme.Current().DiffStatusBarStyle.Width(innerW).Render(statusBar)
	leftPane := connectPaneTop(v.renderLeftPane(), true, false)
	rightPane := connectPaneTop(v.renderRightPane(), false, true)
	panes := lipgloss.JoinHorizontal(lipgloss.Top, leftPane, rightPane)

	return lipgloss.JoinVertical(lipgloss.Left, styledBar, panes)
}

// connectPaneTop replaces the top-left and/or top-right rounded corners of a
// bordered pane with T-junctions so the pane visually connects to the status
// bar border directly above it.
func connectPaneTop(rendered string, left, right bool) string {
	lines := strings.SplitN(rendered, "\n", 2)
	if len(lines) == 0 {
		return rendered
	}
	if left {
		lines[0] = strings.Replace(lines[0], "╭", "├", 1)
	}
	if right {
		if idx := strings.LastIndex(lines[0], "╮"); idx >= 0 {
			lines[0] = lines[0][:idx] + "┤" + lines[0][idx+len("╮"):]
		}
	}
	return strings.Join(lines, "\n")
}

// renderDiffLabel returns the styled left-hand label for Diffs status bars,
// e.g. "**Ticket: proj/ticket** (implement)".
func renderDiffLabel(identifier, phase string, isProject bool) string {
	kind := "Ticket"
	if isProject {
		kind = "Project"
	}
	boldPart := theme.Current().DiffLabelBold.Render(fmt.Sprintf("%s: %s", kind, identifier))
	return fmt.Sprintf("%s (%s)", boldPart, phase)
}

// renderStatusBar renders the status bar with ticket info and selection count.
// width is the inner content width (excluding border overhead).
func (v DiffView) renderStatusBar(width int) string {
	left := renderDiffLabel(v.identifier, v.phase, v.isProject)

	if v.errorMsg != "" {
		errText := theme.Current().DiffErrorStyle.Render(v.errorMsg)
		spacer := width - lipgloss.Width(left) - lipgloss.Width(errText)
		if spacer < 2 {
			spacer = 2
		}
		return left + strings.Repeat(" ", spacer) + errText
	}

	n := v.selectedCount()
	noun := "commits"
	if n == 1 {
		noun = "commit"
	}
	right := fmt.Sprintf("%d %s selected", n, noun)

	spacer := width - lipgloss.Width(left) - lipgloss.Width(right)
	if spacer < 2 {
		spacer = 2
	}
	return left + strings.Repeat(" ", spacer) + right
}

// renderLeftPane renders the commit list pane.
func (v DiffView) renderLeftPane() string {
	w := v.leftPaneWidth() - viewBorderOverhead
	if w < 1 {
		w = 1
	}
	h := v.commitListHeight()

	if len(v.rows) == 0 {
		return theme.Current().ViewPaneStyle.Width(w).Height(h).
			Render(lipgloss.Place(w, h, lipgloss.Center, lipgloss.Center,
				theme.Current().EmptyStateStyle.Render("No commits")))
	}

	lo, hi := v.selectionRange()
	end := v.offset + h
	if end > len(v.rows) {
		end = len(v.rows)
	}

	var sb strings.Builder
	for i := v.offset; i < end; i++ {
		sb.WriteString(v.renderCommitRow(i, w, lo, hi))
		if i < end-1 {
			sb.WriteString("\n")
		}
	}

	return theme.Current().ViewPaneStyle.Width(w).Height(h).Render(clipLines(sb.String(), h))
}

// renderCommitRow renders a single row in the commit list with appropriate styling.
func (v DiffView) renderCommitRow(i, w, lo, hi int) string {
	row := v.rows[i]
	if row.separator {
		return theme.Current().DiffSeparatorStyle.Render(strings.Repeat("─", w))
	}
	label := truncateLine(renderCommitLabel(row.commit), w)
	if i == v.cursor {
		return theme.Current().DiffSelectedStyle.Width(w).Render(label)
	}
	if i >= lo && i <= hi {
		return theme.Current().DiffRangeStyle.Width(w).Render(label)
	}
	// Style the hash prefix for unselected rows.
	h := row.commit.Hash
	if h != git.UncommittedHash && len(h) > 4 {
		h = h[:4]
	}
	return theme.Current().CommitHashStyle.Render(h) + label[len(h):]
}

// renderRightPane renders the git show --stat preview pane.
func (v DiffView) renderRightPane() string {
	w := v.rightPaneWidth() - viewBorderOverhead
	if w < 1 {
		w = 1
	}
	h := v.commitListHeight()

	if v.statOutput == "" {
		content := theme.Current().EmptyStateStyle.Render("(no preview)")
		return theme.Current().ViewPaneStyle.Width(w).Height(h).Render(clipLines(content, h))
	}

	content := renderStatPane(v.statOutput, w)
	return theme.Current().ViewPaneStyle.Width(w).Height(h).Render(clipLines(content, h))
}

// renderStatPane styles the git show --stat output for display in the preview
// pane: the commit subject (first line) is bolded, and '+'/'-' characters in
// stat lines are tinted green/red the way `git` colorizes them in a terminal.
//
// Lines are trimmed of leading indent (git --stat indents file rows) before
// being wrapped to the pane width.
func renderStatPane(content string, width int) string {
	lines := strings.Split(content, "\n")
	var out []string
	th := theme.Current()
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " ")
		pieces := wrapLine(trimmed, width)
		switch {
		case i == 0:
			for j, p := range pieces {
				pieces[j] = th.DiffLabelBold.Render(p)
			}
		case isStatLine(trimmed):
			for j, p := range pieces {
				pieces[j] = colorizeStatPlusMinus(p, th)
			}
		}
		out = append(out, pieces...)
	}
	return strings.Join(out, "\n")
}

// isStatLine reports whether a line from `git show --stat` output belongs to
// the stat section (file rows like "foo.go | 5 ++---" or the summary line
// "1 file changed, 3 insertions(+), 2 deletions(-)").
func isStatLine(line string) bool {
	if strings.Contains(line, "|") && (strings.ContainsAny(line, "+-") || strings.Contains(line, "Bin")) {
		return true
	}
	return strings.Contains(line, "file changed") || strings.Contains(line, "files changed")
}

// colorizeStatPlusMinus returns line with runs of '+' tinted green and runs
// of '-' tinted red, matching terminal `git status`/`git diff --stat` output.
func colorizeStatPlusMinus(line string, th *theme.Theme) string {
	var b strings.Builder
	runes := []rune(line)
	for i := 0; i < len(runes); {
		c := runes[i]
		if c == '+' || c == '-' {
			j := i + 1
			for j < len(runes) && runes[j] == c {
				j++
			}
			run := string(runes[i:j])
			if c == '+' {
				b.WriteString(th.DiffStatAddStyle.Render(run))
			} else {
				b.WriteString(th.DiffStatRemoveStyle.Render(run))
			}
			i = j
			continue
		}
		b.WriteRune(c)
		i++
	}
	return b.String()
}

// ── KeyBindings ──────────────────────────────────────────────────────────────

func (v DiffView) KeyBindings() []KeyBinding {
	if v.viewer != nil {
		return v.viewer.KeyBindings()
	}
	return []KeyBinding{
		{Key: "↑/↓", Description: "Navigate commits"},
		{Key: "PgUp/PgDn", Description: "Page navigate"},
		{Key: "Shift+↑/↓", Description: "Extend selection range"},
		{Key: "T", Description: "Open terminal in worktree"},
		{Key: "E", Description: "Open worktree in Cursor"},
		{Key: "Tab/Enter", Description: "View diff"},
	}
}

// HintPairs returns alternating key/description pairs for the footer hint bar.
// The root model calls this instead of inspecting DiffView internals.
func (v DiffView) HintPairs() []string {
	if v.viewer != nil {
		if v.viewer.lineSelectMode {
			return []string{"↑/↓", "move", "PgUp/Dn", "page", "</>", "top/bottom", "Enter", "view CR", "R", "change request", "C", "collapse/expand", "Esc", "exit select", "Tab", "back"}
		}
		return []string{"↑/↓", "scroll", "PgUp/Dn", "page", "</>", "top/bottom", "Enter", "select lines", "/", "search", "C", "collapse/expand", "Tab/Esc", "back"}
	}
	return []string{"↑/↓", "navigate", "PgUp/Dn", "page", "Shift+↑/↓", "extend range", "T", "open terminal", "E", "open editor", "Tab", "view diff"}
}

func (v DiffView) Label() string { return "F4:Diffs" }
