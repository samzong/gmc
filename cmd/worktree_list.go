package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/mattn/go-isatty"
	"github.com/mattn/go-runewidth"
	"github.com/samzong/gmc/internal/stringsutil"
	"github.com/samzong/gmc/internal/worktree"
	"github.com/spf13/cobra"
)

type WorktreeJSON struct {
	Repository     string              `json:"repository,omitempty"`
	Locked         bool                `json:"locked,omitempty"`
	Prunable       bool                `json:"prunable,omitempty"`
	Name           string              `json:"name"`
	Path           string              `json:"path"`
	Branch         string              `json:"branch"`
	Commit         string              `json:"commit"`
	Status         string              `json:"status"`
	DiffBase       string              `json:"diff_base,omitempty"`
	ChangedFiles   *int                `json:"changed_files,omitempty"`
	Insertions     *int                `json:"insertions,omitempty"`
	Deletions      *int                `json:"deletions,omitempty"`
	ReviewProvider string              `json:"review_provider,omitempty"`
	ReviewNumber   int                 `json:"review_number,omitempty"`
	ReviewState    string              `json:"review_state,omitempty"`
	ReviewURL      string              `json:"review_url,omitempty"`
	AllocatedBytes *uint64             `json:"allocated_bytes,omitempty"`
	Issues         []WorktreeIssueJSON `json:"issues,omitempty"`
}

type WorktreeIssueJSON struct {
	Source  string `json:"source"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type worktreeSizes map[string]worktree.AllocatedSize

func loadWorktreeSizes(w io.Writer, worktrees []worktree.Info) worktreeSizes {
	paths := make([]string, 0, len(worktrees))
	for _, wt := range worktrees {
		paths = append(paths, wt.Path)
	}
	return collectWorktreeSizes(w, worktree.MeasureAllocatedAll(paths))
}

func collectWorktreeSizes(w io.Writer, measured []worktree.AllocatedSize) worktreeSizes {
	sizes := make(worktreeSizes, len(measured))
	for _, size := range measured {
		sizes[size.Path] = size
		if size.Err != nil && !size.RootMissing() {
			fmt.Fprintf(w, "Warning: cannot measure size of %s: %s\n",
				sanitizeForTerminal(abbrevPath(size.Path)), sanitizeForTerminal(size.Err.Error()))
		}
	}
	return sizes
}

func (s worktreeSizes) bytes(path string) *uint64 {
	size, ok := s[path]
	if !ok || size.Err != nil {
		return nil
	}
	return &size.Bytes
}

func (s worktreeSizes) issues(path string) []WorktreeIssueJSON {
	size, ok := s[path]
	if !ok || size.Err == nil {
		return nil
	}
	return []WorktreeIssueJSON{{Source: "size", Code: worktree.MeasureErrorCode(size.Err), Message: size.Err.Error()}}
}

func (s worktreeSizes) text(path string) string {
	bytes := s.bytes(path)
	if bytes == nil {
		return "-"
	}
	return worktree.FormatAllocatedSize(*bytes)
}

func (s worktreeSizes) width() int {
	width := len("SIZE")
	for path := range s {
		width = max(width, runewidth.StringWidth(s.text(path)))
	}
	return width
}

func runWorktreeListAll(cmd *cobra.Command) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Scanning %s for worktrees...\n", sanitizeForTerminal(abbrevPath(home)))
	result, err := worktree.Scan(home)
	if err != nil {
		return err
	}
	for _, warning := range result.Warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", sanitizeForTerminal(warning.Error()))
	}
	sizes := loadWorktreeSizes(cmd.ErrOrStderr(), result.Worktrees)
	if outputFormat() == "json" {
		items := make([]WorktreeJSON, 0, len(result.Worktrees))
		for _, wt := range result.Worktrees {
			items = append(items, WorktreeJSON{
				Repository: wt.Repository, Name: result.Names[wt.Path], Path: wt.Path,
				Branch: wt.Branch, Commit: wt.Commit, Status: wt.Status, Locked: wt.IsLocked, Prunable: wt.IsPrunable,
				AllocatedBytes: sizes.bytes(wt.Path), Issues: sizes.issues(wt.Path),
			})
		}
		return printJSON(cmd.OutOrStdout(), items)
	}
	if len(result.Worktrees) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No linked worktrees found.")
		return nil
	}
	printWorktreeListAll(cmd.OutOrStdout(), result.Worktrees, sizes, colorEnabled(cmd.OutOrStdout()))
	return nil
}

func printWorktreeListAll(w io.Writer, worktrees []worktree.Info, sizes worktreeSizes, color bool) {
	sizeWidth := sizes.width()
	current, _ := worktree.NewClient(worktree.Options{}).CurrentWorktree(worktrees)
	for start := 0; start < len(worktrees); {
		end := start + 1
		for end < len(worktrees) && worktrees[end].Repository == worktrees[start].Repository {
			end++
		}
		if start > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintln(w, sanitizeForTerminal(abbrevPath(worktrees[start].Repository)))
		printWorktreeListAllGroup(w, worktrees[start:end], sizes, sizeWidth, current.Path, color)
		start = end
	}
}

func printWorktreeListAllGroup(
	w io.Writer, worktrees []worktree.Info, sizes worktreeSizes, sizeWidth int, current string, color bool,
) {
	rows := [][]string{{"PATH", "BRANCH", "COMMIT", "SIZE", "STATUS"}}
	for _, wt := range worktrees {
		status := wt.Status
		if wt.IsLocked {
			status += ", locked"
		}
		if wt.IsPrunable {
			status += ", prunable"
		}
		rows = append(rows, []string{sanitizeForTerminal(abbrevPath(wt.Path)), sanitizeForTerminal(wt.Branch),
			stringsutil.ShortHash(wt.Commit, 7, ""), sizes.text(wt.Path), status})
	}
	widths := make([]int, 3)
	for _, row := range rows {
		for i := range widths {
			widths[i] = max(widths[i], runewidth.StringWidth(row[i]))
		}
	}
	for index, row := range rows {
		var line strings.Builder
		for i, width := range widths {
			cell := row[i]
			if i == 0 && index > 0 && worktrees[index-1].Path == current {
				cell = paint(cell, sgrBold, color)
			}
			line.WriteString(padVisibleRight(cell, runewidth.StringWidth(row[i]), width+2))
		}
		if index == 0 {
			line.WriteString(padVisibleLeft(row[3], runewidth.StringWidth(row[3]), sizeWidth) + "  " + row[4])
			fmt.Fprintln(w, paint(line.String(), sgrDim, color))
			continue
		}
		line.WriteString(padVisibleLeft(colorSize(row[3], color), runewidth.StringWidth(row[3]), sizeWidth) + "  ")
		line.WriteString(colorStatus(row[4], color))
		fmt.Fprintln(w, line.String())
	}
}

func filterBareWorktrees(worktrees []worktree.Info) []worktree.Info {
	var filtered []worktree.Info
	for _, wt := range worktrees {
		if wt.IsBare || filepath.Base(wt.Path) == ".bare" {
			continue
		}
		filtered = append(filtered, wt)
	}
	return filtered
}

func runWorktreeList(wtClient *worktree.Client, showCurrent bool) error {
	worktrees, err := wtClient.List()
	if err != nil {
		return err
	}
	worktrees = filterBareWorktrees(worktrees)
	root := getDisplayRoot(wtClient)
	paths := make([]string, len(worktrees))
	for i := range worktrees {
		worktrees[i].Status = knownWorktreeStatus(wtClient, root, worktrees[i])
		paths[i] = worktrees[i].Path
	}

	var (
		reviews    worktree.ReviewLookup
		details    []worktree.ListDetail
		detailsErr error
		measured   []worktree.AllocatedSize
		wg         sync.WaitGroup
	)
	wg.Go(func() {
		reviews = loadWorktreeReviews(wtClient, worktrees)
	})
	wg.Go(func() {
		details, detailsErr = wtClient.ListDetails(worktrees, wtDiffBase)
	})
	wg.Go(func() {
		measured = worktree.MeasureAllocatedAll(paths)
	})
	wg.Wait()

	if detailsErr != nil {
		return detailsErr
	}
	diffStats := make(map[string]worktree.DiffStat, len(worktrees))
	for i, detail := range details {
		worktrees[i].Status = detail.Status
		if detail.DiffStat != nil {
			diffStats[worktrees[i].Path] = *detail.DiffStat
		}
	}
	sizes := collectWorktreeSizes(errWriter(), measured)
	if outputFormat() == "json" {
		items := buildWorktreeJSON(wtClient, worktrees, reviews.Reviews, diffStats, sizes)
		if err := printJSON(outWriter(), items); err != nil {
			return err
		}
		printReviewWarning(errWriter(), reviews)
		return nil
	}
	if showCurrent {
		fmt.Fprintln(outWriter(), "Current Worktrees:")
	} else if len(worktrees) == 0 {
		fmt.Fprintln(outWriter(), "No worktrees found.")
		return nil
	}
	printWorktreeTable(wtClient, worktrees, reviews.Reviews, diffStats, sizes, colorEnabled(outWriter()))
	if showCurrent {
		if wt, ok := wtClient.CurrentWorktree(worktrees); ok {
			fmt.Fprintf(outWriter(), "\nYou are here: %s (branch: %s)\n", wtClient.WorktreeName(wt, worktrees), wt.Branch)
		}
	}
	printReviewWarning(outWriter(), reviews)
	return nil
}

func getDisplayRoot(wtClient *worktree.Client) string {
	root, err := wtClient.GetWorktreeRoot()
	if err != nil || root == "" {
		return ""
	}
	bareDir := filepath.Join(root, ".bare")
	if info, err := os.Stat(bareDir); err == nil && info.IsDir() {
		return root
	}
	return filepath.Dir(root)
}

func isExternalWorktree(displayRoot, wtPath string) bool {
	if displayRoot == "" {
		return false
	}
	rel, err := filepath.Rel(displayRoot, wtPath)
	if err != nil {
		return true
	}
	return strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".."
}

func abbrevPath(path string) string {
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(path, home+string(filepath.Separator)) {
		return "~" + path[len(home):]
	}
	return path
}

func resolveWorktreeStatus(wtClient *worktree.Client, root string, wt worktree.Info) string {
	if status := knownWorktreeStatus(wtClient, root, wt); status != "" {
		return status
	}
	if wt.Status != "" {
		return wt.Status
	}
	return wtClient.GetWorktreeStatus(wt.Path)
}

func knownWorktreeStatus(wtClient *worktree.Client, root string, wt worktree.Info) string {
	if !wt.IsBare {
		if _, err := os.Stat(wt.Path); os.IsNotExist(err) {
			return "missing"
		}
	}
	if wt.IsBare {
		return "bare"
	}
	if !wtClient.IsGlobalWorktree(wt) && (isExternalWorktree(root, wt.Path) || worktree.IsAgentWorktree(wt.Path)) {
		return "agent"
	}
	return ""
}

func formatWorktreeStatus(status string, stat worktree.DiffStat, ok bool) string {
	if !ok || !stat.HasChanges() {
		return status
	}
	diffStat := formatDiffStat(stat)
	if status == "" || status == "clean" {
		return diffStat
	}
	return status + ", " + diffStat
}

func formatDiffStat(stat worktree.DiffStat) string {
	fileLabel := "files"
	if stat.Files == 1 {
		fileLabel = "file"
	}
	return fmt.Sprintf("%d %s (+%d -%d)", stat.Files, fileLabel, stat.Insertions, stat.Deletions)
}

func loadWorktreeReviews(wtClient *worktree.Client, worktrees []worktree.Info) worktree.ReviewLookup {
	if !wtShowPR || len(worktrees) == 0 {
		return worktree.ReviewLookup{}
	}
	return wtClient.ReviewStates(worktrees)
}

func printReviewWarning(w io.Writer, reviews worktree.ReviewLookup) {
	if reviews.Warning == "" {
		return
	}
	fmt.Fprintln(w, "Warning: "+reviews.Warning)
}

func formatWorktreeReview(reviews map[string]worktree.ReviewInfo, branch string) string {
	if reviews == nil {
		return ""
	}
	review, ok := reviews[branch]
	if !ok {
		return "-"
	}
	if review.State == "" {
		return fmt.Sprintf("#%d", review.Number)
	}
	return fmt.Sprintf("#%d %s", review.Number, review.State)
}

func formatWorktreeReviewDisplay(reviews map[string]worktree.ReviewInfo, branch string, links bool) string {
	text := formatWorktreeReview(reviews, branch)
	if text == "" || text == "-" || !links {
		return text
	}
	review, ok := reviews[branch]
	if !ok || review.URL == "" || review.Number == 0 {
		return text
	}
	number := fmt.Sprintf("#%d", review.Number)
	linked := fmt.Sprintf("\x1b]8;;%s\x1b\\%s\x1b]8;;\x1b\\", review.URL, number)
	return strings.Replace(text, number, linked, 1)
}

func terminalLinksEnabled(w io.Writer) bool {
	file, ok := w.(*os.File)
	if !ok || os.Getenv("TERM") == "dumb" {
		return false
	}
	return isatty.IsTerminal(file.Fd()) || isatty.IsCygwinTerminal(file.Fd())
}

func padVisibleRight(text string, visibleLen int, width int) string {
	if visibleLen >= width {
		return text
	}
	return text + strings.Repeat(" ", width-visibleLen)
}

func padVisibleLeft(text string, visibleLen int, width int) string {
	if visibleLen >= width {
		return text
	}
	return strings.Repeat(" ", width-visibleLen) + text
}

func printWorktreeTable(
	wtClient *worktree.Client,
	worktrees []worktree.Info,
	reviews map[string]worktree.ReviewInfo,
	diffStats map[string]worktree.DiffStat,
	sizes worktreeSizes,
	color bool,
) {
	if len(worktrees) == 0 {
		return
	}

	root := getDisplayRoot(wtClient)
	writer := outWriter()
	links := terminalLinksEnabled(writer)

	maxName := len("Name")
	maxBranch := len("Branch")
	maxPR := len("PR")
	for _, wt := range worktrees {
		name := wtClient.WorktreeName(wt, worktrees)
		maxName = max(maxName, runewidth.StringWidth(name))
		maxBranch = max(maxBranch, runewidth.StringWidth(wt.Branch))
		maxPR = max(maxPR, runewidth.StringWidth(formatWorktreeReview(reviews, wt.Branch)))
	}

	maxName += 2
	maxBranch += 2
	maxPR += 2

	reviewHeading := ""
	if reviews != nil {
		reviewHeading = fmt.Sprintf("%-*s ", maxPR, "PR")
	}
	sizeWidth := sizes.width()
	heading := fmt.Sprintf("%-*s %-*s %-8s %s%*s  STATUS", maxName, "NAME", maxBranch, "BRANCH", "COMMIT",
		reviewHeading, sizeWidth, "SIZE")
	fmt.Fprintln(writer, paint(heading, sgrDim, color))
	current, _ := wtClient.CurrentWorktree(worktrees)

	for _, wt := range worktrees {
		name := wtClient.WorktreeName(wt, worktrees)
		shortCommit := stringsutil.ShortHash(wt.Commit, 7, "")
		stat, hasStat := diffStats[wt.Path]
		status := formatWorktreeStatus(resolveWorktreeStatus(wtClient, root, wt), stat, hasStat)
		reviewColumn := ""
		if reviews != nil {
			text := formatWorktreeReview(reviews, wt.Branch)
			display := colorReview(reviews, wt.Branch, formatWorktreeReviewDisplay(reviews, wt.Branch, links), color)
			reviewColumn = padVisibleRight(display, runewidth.StringWidth(text), maxPR) + " "
		}
		sizeText := sizes.text(wt.Path)
		sizeColumn := padVisibleLeft(colorSize(sizeText, color), runewidth.StringWidth(sizeText), sizeWidth) + "  "
		nameCell := name
		if wt.Path == current.Path {
			nameCell = paint(name, sgrBold, color)
		}
		fmt.Fprintf(writer, "%s %s %-8s %s%s%s\n",
			padVisibleRight(nameCell, runewidth.StringWidth(name), maxName),
			padVisibleRight(wt.Branch, runewidth.StringWidth(wt.Branch), maxBranch),
			shortCommit, reviewColumn, sizeColumn, colorStatus(status, color))
	}
}

func buildWorktreeJSON(
	wtClient *worktree.Client,
	worktrees []worktree.Info,
	reviews map[string]worktree.ReviewInfo,
	diffStats map[string]worktree.DiffStat,
	sizes worktreeSizes,
) []WorktreeJSON {
	root := getDisplayRoot(wtClient)
	result := make([]WorktreeJSON, 0, len(worktrees))
	for _, wt := range worktrees {
		stat, hasStat := diffStats[wt.Path]
		item := WorktreeJSON{
			Name:           wtClient.WorktreeName(wt, worktrees),
			Path:           wt.Path,
			Branch:         wt.Branch,
			Commit:         wt.Commit,
			Status:         resolveWorktreeStatus(wtClient, root, wt),
			Prunable:       wt.IsPrunable,
			AllocatedBytes: sizes.bytes(wt.Path),
			Issues:         sizes.issues(wt.Path),
		}
		if hasStat && stat.HasChanges() {
			item.DiffBase = stat.Base
			item.ChangedFiles = &stat.Files
			item.Insertions = &stat.Insertions
			item.Deletions = &stat.Deletions
		}
		if reviews != nil {
			if review, ok := reviews[wt.Branch]; ok {
				item.ReviewProvider = review.Provider
				item.ReviewNumber = review.Number
				item.ReviewState = review.State
				item.ReviewURL = review.URL
			} else {
				item.ReviewState = "none"
			}
		}
		result = append(result, item)
	}
	return result
}
