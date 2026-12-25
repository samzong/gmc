package worktree

import (
	"errors"
	"strings"
)

func (c *Client) resolveBaseBranchWithPolicy(repoDir string, override string, allowHeadFallback bool) (string, error) {
	if override != "" {
		return override, nil
	}
	if repoDir == "" {
		return "", errors.New("cannot determine base branch: repository root is empty")
	}

	candidates := []string{
		"refs/remotes/origin/HEAD",
		"refs/remotes/upstream/HEAD",
	}
	if allowHeadFallback {
		candidates = append(candidates, "HEAD")
	}
	for _, ref := range candidates {
		if resolved := c.gitSymbolicRef(repoDir, ref); resolved != "" {
			return resolved, nil
		}
	}

	for _, branch := range []string{"main", "master"} {
		if c.gitRefExists(repoDir, "refs/heads/"+branch) {
			return branch, nil
		}
	}

	return "", errors.New("could not determine base branch; specify with --base")
}

func (c *Client) remoteExists(repoDir string, name string) bool {
	result, err := c.runner.Run("-C", repoDir, "remote", "get-url", name)
	return err == nil && strings.TrimSpace(result.StdoutString(true)) != ""
}

func (c *Client) gitSymbolicRef(repoDir string, ref string) string {
	return c.getGitOutput(repoDir, "symbolic-ref", "--short", ref)
}

func (c *Client) gitRefExists(repoDir string, ref string) bool {
	_, err := c.runner.Run("-C", repoDir, "rev-parse", "--verify", ref)
	return err == nil
}

type repoRefSnapshot struct {
	commits map[string]string
	lower   map[string]int
}

func (c *Client) repoRefsCached() *repoRefSnapshot {
	if err := c.ensureInit(); err != nil || c.repoDir == "" {
		return nil
	}
	c.refMu.Lock()
	defer c.refMu.Unlock()
	if !c.refDone {
		c.refSnap = c.loadRepoRefSnapshot(c.repoDir)
		c.refDone = true
	}
	return c.refSnap
}

func (c *Client) loadRepoRefSnapshot(repoDir string) *repoRefSnapshot {
	res, err := c.runner.Run("--no-optional-locks", "-C", repoDir, "for-each-ref", "--format=%(refname)%00%(objectname)")
	if err != nil {
		return nil
	}
	snap := &repoRefSnapshot{
		commits: make(map[string]string),
		lower:   make(map[string]int),
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(res.Stdout), "\n"), "\n") {
		refname, sha, ok := strings.Cut(line, "\x00")
		if !ok || refname == "" || sha == "" {
			continue
		}
		snap.commits[refname] = sha
		snap.lower[strings.ToLower(refname)]++
	}
	return snap
}

func (s *repoRefSnapshot) matchesWorktree(wt Info) bool {
	if s == nil || wt.Branch == "" || wt.Branch == "(detached)" || wt.Commit == "" {
		return false
	}
	full := "refs/heads/" + wt.Branch
	return s.commits[full] == wt.Commit && s.lower[strings.ToLower(full)] == 1
}

func (c *Client) isOriginBranchPushed(snap *repoRefSnapshot, branch string) bool {
	if branch == "" {
		return false
	}
	if snap == nil {
		return c.branchPushedToOrigin(branch)
	}
	full := "refs/remotes/origin/" + branch
	if snap.commits[full] != "" {
		return true
	}
	if snap.lower[strings.ToLower(full)] > 0 {
		return c.branchPushedToOrigin(branch)
	}
	return false
}

func (c *Client) cachedDefaultDiffBase() (string, bool) {
	if err := c.ensureInit(); err != nil || c.repoDir == "" {
		return "", false
	}
	c.refMu.Lock()
	defer c.refMu.Unlock()
	if !c.defaultDone {
		if base, err := c.resolveDefaultDiffBase(c.repoDir); err == nil {
			c.defaultBase = base
			c.defaultBaseOK = true
		}
		c.defaultDone = true
	}
	return c.defaultBase, c.defaultBaseOK
}

func (c *Client) cachedBaseCommit(base string) (string, bool) {
	if !isSharedDiffBaseRef(base) {
		return "", false
	}
	if err := c.ensureInit(); err != nil || c.repoDir == "" {
		return "", false
	}
	c.refMu.Lock()
	if sha, ok := c.baseCommits[base]; ok {
		c.refMu.Unlock()
		return sha, sha != ""
	}
	c.refMu.Unlock()

	sha := c.getGitOutput(c.repoDir, "--no-optional-locks", "rev-parse", "--verify", "--quiet", base+"^{commit}")

	c.refMu.Lock()
	if c.baseCommits == nil {
		c.baseCommits = make(map[string]string)
	}
	c.baseCommits[base] = sha
	c.refMu.Unlock()
	return sha, sha != ""
}

func isSharedDiffBaseRef(ref string) bool {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.Contains(ref, "@") {
		return false
	}
	if !strings.Contains(ref, "/") && strings.ToUpper(ref) == ref {
		return false
	}
	trimmed := strings.TrimPrefix(ref, "refs/")
	for _, prefix := range []string{"worktree", "worktrees", "main-worktree", "bisect", "rewritten"} {
		if trimmed == prefix || strings.HasPrefix(trimmed, prefix+"/") {
			return false
		}
	}
	return true
}

func (c *Client) resolveWorktreeDiffBase(wtPath, override string) (string, bool) {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return trimmed, true
	}
	if strings.TrimSpace(wtPath) == "" {
		return "", false
	}
	up := c.getGitOutput(
		wtPath, "--no-optional-locks", "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}",
	)
	if up != "" {
		return up, true
	}
	return c.cachedDefaultDiffBase()
}
