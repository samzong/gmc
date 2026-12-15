package worktree

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/samzong/gmc/internal/gitutil"
)

type PruneOptions struct {
	BaseBranch string
	Force      bool
	DryRun     bool
	PRAware    bool
	Branches   bool
}

type PruneEntry struct {
	Repository string `json:"repository,omitempty"`
	Name       string `json:"name"`
	Branch     string `json:"branch"`
	PRNum      int    `json:"pr_number,omitempty"`
	PRState    string `json:"pr_state"`
	Action     string `json:"action"`
	Reason     string `json:"reason"`
}

type PruneCandidate struct {
	Name   string
	Branch string
	Status string
}

type PruneResult struct {
	Report
	Candidates   []PruneCandidate
	PruneEntries []PruneEntry
}

type pruneCandidate struct {
	wt   Info
	name string
}

func (p pruneCandidate) hasWorktree() bool {
	return p.wt.Path != ""
}

var ghRunFunc = ghRunDefault

func ghRunDefault(repoDir string, env []string, args ...string) ([]byte, error) {
	if _, err := exec.LookPath("gh"); err != nil {
		return nil, errors.New("gh CLI not found: install from https://cli.github.com")
	}
	cmd := exec.Command("gh", args...)
	cmd.Dir = repoDir
	cmd.Env = env
	return cmd.Output()
}

func (c *Client) Prune(opts PruneOptions) (PruneResult, error) {
	var result PruneResult

	if err := c.ensureInit(); err != nil {
		return result, fmt.Errorf("failed to find worktree root: %w", err)
	}
	if !opts.DryRun {
		defer c.InvalidateList()
	}

	baseBranch, err := c.resolveBaseBranch(c.worktreeRoot, opts.BaseBranch)
	if err != nil {
		return result, err
	}

	candidates, repoDir, err := c.collectPruneCandidates(c.worktreeRoot, baseBranch, &result.Report)
	if err != nil {
		return result, err
	}
	if opts.Branches {
		orphans, err := c.collectOrphanBranchCandidates(repoDir, baseBranch)
		if err != nil {
			return result, err
		}
		candidates = append(candidates, orphans...)
	}

	if opts.PRAware {
		return c.prunePRAware(opts, candidates, repoDir, result)
	}
	return c.pruneClassic(opts, candidates, c.worktreeRoot, baseBranch, result)
}

func (c *Client) collectPruneCandidates(root, baseBranch string, report *Report) ([]pruneCandidate, string, error) {
	baseBranchName := localBranchName(baseBranch)

	worktrees, err := c.ListCached()
	if err != nil {
		return nil, "", err
	}

	repoDir := repoDirForGit(root)
	pp, err := c.RemovalPolicy(worktrees)
	if err != nil {
		return nil, "", err
	}
	var candidates []pruneCandidate
	for _, wt := range worktrees {
		if pp.IsProtected(wt) {
			continue
		}
		name := c.WorktreeName(wt, worktrees)
		if c.IsGlobalWorktree(wt) {
			if info, err := os.Stat(wt.Path); err != nil || !info.IsDir() {
				report.Warn(fmt.Sprintf("Skipped %s: %s", name, unavailableGlobalWorktreeMessage(wt.Path)))
				continue
			}
		}
		if wt.ManuallyLocked() {
			report.Warn(fmt.Sprintf("Skipped %s: worktree is locked", name))
			continue
		}
		if wt.Branch == "" || wt.Branch == "(detached)" {
			report.Warn(fmt.Sprintf("Skipped %s: detached HEAD", name))
			continue
		}
		if wt.Branch == baseBranchName {
			report.Warn(fmt.Sprintf("Skipped %s: base branch '%s'", name, baseBranchName))
			continue
		}
		candidates = append(candidates, pruneCandidate{wt: wt, name: name})
	}

	return candidates, repoDir, nil
}

func (c *Client) collectOrphanBranchCandidates(
	repoDir, baseBranch string,
) ([]pruneCandidate, error) {
	worktrees, err := c.ListCached()
	if err != nil {
		return nil, err
	}
	pp, err := c.NewProtectionPolicy()
	if err != nil {
		return nil, err
	}

	claimed := make(map[string]struct{}, len(worktrees)+2)
	claimed[localBranchName(baseBranch)] = struct{}{}
	claimed[pp.MainBranch] = struct{}{}
	for _, wt := range worktrees {
		claimed[wt.Branch] = struct{}{}
	}

	result, err := c.runner.Run("-C", repoDir, "branch", "--format=%(refname:lstrip=2)")
	if err != nil {
		return nil, gitutil.WrapGitError("failed to list branches", result, err)
	}

	var orphans []pruneCandidate
	for _, branch := range strings.Split(result.StdoutString(true), "\n") {
		branch = strings.TrimSpace(branch)
		if branch == "" {
			continue
		}
		if _, ok := claimed[branch]; ok {
			continue
		}
		orphans = append(orphans, pruneCandidate{wt: Info{Branch: branch}})
	}
	return orphans, nil
}

func listPRs(repoDir string, env []string, filters ...string) ([]githubReviewInfo, error) {
	args := []string{"pr", "list", "--json", "number,state,headRefName,headRefOid"}
	out, err := ghRunFunc(repoDir, env, append(args, filters...)...)
	if err != nil {
		return nil, fmt.Errorf("gh pr list failed: %w", err)
	}
	var prs []githubReviewInfo
	if err := json.Unmarshal(out, &prs); err != nil {
		return nil, fmt.Errorf("failed to parse gh output: %w", err)
	}
	return prs, nil
}

func ghPRStates(repoDir string, env []string, candidates []pruneCandidate) (map[string]githubReviewInfo, error) {
	const limit = 300
	prs, err := listPRs(repoDir, env, "--state", "all", "--limit", strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	m := make(map[string]githubReviewInfo, len(prs))
	for _, pr := range prs {
		pr.State = strings.ToUpper(pr.State)
		if _, exists := m[pr.HeadRefName]; !exists || pr.State == "OPEN" {
			m[pr.HeadRefName] = pr
		}
	}
	if len(prs) >= limit {
		for _, cand := range candidates {
			branch := cand.wt.Branch
			if m[branch].State != "MERGED" {
				continue
			}
			open, err := listPRs(repoDir, env, "--state", "open", "--head", branch, "--limit", "1")
			if err != nil {
				return nil, err
			}
			if len(open) > 0 {
				m[branch] = open[0]
			}
		}
	}
	return m, nil
}

func (c *Client) prunePRAware(
	opts PruneOptions, candidates []pruneCandidate, repoDir string, result PruneResult,
) (PruneResult, error) {
	prMap, err := ghPRStates(repoDir, c.runner.Env, candidates)
	if err != nil {
		return result, err
	}

	for _, cand := range candidates {
		pr := prMap[cand.wt.Branch]
		entry := PruneEntry{
			Name: cand.name, Branch: cand.wt.Branch,
			PRNum: pr.Number, PRState: pr.State, Action: "skipped",
		}
		switch pr.State {
		case "MERGED":
			entry.Reason = "PR merged"
			ref := "refs/heads/" + cand.wt.Branch
			switch {
			case pr.HeadRefOid == "" || pr.HeadRefOid != c.getGitOutput(repoDir, "rev-parse", "--verify", ref):
				entry.Reason = "local branch tip does not match the merged PR head"
			case cand.hasWorktree() && c.getGitOutput(cand.wt.Path, "symbolic-ref", "-q", "HEAD") != ref:
				entry.Reason = "worktree no longer has this branch checked out"
			case cand.hasWorktree() && c.GetWorktreeStatus(cand.wt.Path) != "clean" && !opts.Force:
				entry.Reason = "PR merged but worktree has uncommitted changes"
			case opts.DryRun:
				entry.Action = "would_remove"
			default:
				if err := c.pruneCandidateRefs(cand, opts.Force, &result.Report); err != nil {
					return result, err
				}
				entry.Action = "removed"
			}
		case "CLOSED":
			entry.Reason = "PR closed, not merged"
		case "OPEN":
			entry.Reason = "PR still open"
		default:
			entry.Reason = "no PR found"
		}
		result.PruneEntries = append(result.PruneEntries, entry)
	}

	if len(result.PruneEntries) == 0 {
		result.Warn("No worktrees to evaluate.")
	}

	return result, nil
}

func (c *Client) pruneClassic(
	opts PruneOptions, candidates []pruneCandidate, root, baseBranch string, result PruneResult,
) (PruneResult, error) {
	repoDir := repoDirForGit(root)
	if c.gitRefExists(repoDir, "refs/heads/"+baseBranch) {
		baseBranch = "refs/heads/" + baseBranch
	} else if c.gitRefExists(repoDir, "refs/remotes/"+baseBranch) {
		baseBranch = "refs/remotes/" + baseBranch
	}
	for _, cand := range candidates {
		merged, err := c.isBranchMerged(root, cand.wt.Branch, baseBranch)
		if err != nil {
			result.Warn(fmt.Sprintf("Skipped %s: %v", cand.name, err))
			continue
		}
		if !merged {
			continue
		}

		var status string
		if cand.hasWorktree() {
			status = c.GetWorktreeStatus(cand.wt.Path)
			if status != "clean" && !opts.Force {
				result.Warn(fmt.Sprintf("Skipped %s: worktree has uncommitted changes (use --force)", cand.name))
				continue
			}
		}

		candidate := PruneCandidate{Name: cand.name, Branch: cand.wt.Branch, Status: status}

		if opts.DryRun {
			if cand.hasWorktree() {
				result.Warn("Would remove worktree: " + cand.wt.Path)
				result.Warn("  Branch: " + cand.wt.Branch)
				result.Warn("  Status: " + status)
			}
			result.Warn("Would delete branch: " + cand.wt.Branch)
			result.Candidates = append(result.Candidates, candidate)
			continue
		}

		if err := c.pruneCandidateRefs(cand, opts.Force, &result.Report); err != nil {
			return result, err
		}
		result.Candidates = append(result.Candidates, candidate)
	}

	if len(result.Candidates) == 0 {
		result.Warn("No worktrees pruned.")
	}

	return result, nil
}

func (c *Client) pruneCandidateRefs(cand pruneCandidate, force bool, report *Report) error {
	if cand.hasWorktree() {
		if err := c.removeWorktree(cand.wt, cand.name, force, report); err != nil {
			return err
		}
	}
	return c.deleteBranches(report, cand.wt.Branch)
}

func (c *Client) resolveBaseBranch(root string, override string) (string, error) {
	return c.resolveBaseBranchWithPolicy(repoDirForGit(root), override, true)
}

func (c *Client) isBranchMerged(root string, branch string, base string) (bool, error) {
	if branch == "" || base == "" {
		return false, errors.New("branch or base is empty")
	}

	return c.isAncestor(repoDirForGit(root), "refs/heads/"+branch, base)
}

func repoDirForGit(root string) string {
	if root == "" {
		return ""
	}
	bareDir := filepath.Join(root, ".bare")
	if info, err := os.Stat(bareDir); err == nil && info.IsDir() {
		return bareDir
	}
	return root
}

func localBranchName(ref string) string {
	if strings.HasPrefix(ref, "refs/heads/") {
		return strings.TrimPrefix(ref, "refs/heads/")
	}
	if strings.HasPrefix(ref, "refs/remotes/") {
		rest := strings.TrimPrefix(ref, "refs/remotes/")
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) == 2 {
			return parts[1]
		}
		return rest
	}
	if strings.HasPrefix(ref, "origin/") || strings.HasPrefix(ref, "upstream/") {
		parts := strings.SplitN(ref, "/", 2)
		if len(parts) == 2 {
			return parts[1]
		}
	}
	return ref
}
