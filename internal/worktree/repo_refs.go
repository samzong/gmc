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
	symrefs map[string]string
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
	res, err := c.runner.Run(
		"--no-optional-locks",
		"-C", repoDir,
		"for-each-ref",
		"--format=%(refname)%00%(objectname)%00%(*objectname)%00%(symref:short)",
		"refs/heads",
		"refs/remotes",
		"refs/tags",
	)
	if err != nil {
		return nil
	}
	snap := &repoRefSnapshot{
		commits: make(map[string]string),
		symrefs: make(map[string]string),
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(res.Stdout), "\n"), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\x00")
		if len(fields) < 4 {
			continue
		}
		refname, obj, peeled, symref := fields[0], fields[1], fields[2], fields[3]
		if refname == "" {
			continue
		}
		sha := obj
		if peeled != "" {
			sha = peeled
		}
		if sha != "" {
			snap.commits[refname] = sha
		}
		if symref != "" {
			snap.symrefs[refname] = symref
		}
	}
	return snap
}

func (s *repoRefSnapshot) refCommit(ref string) (string, bool) {
	if s == nil || ref == "" {
		return "", false
	}
	if strings.HasPrefix(ref, "refs/") {
		sha := s.commits[ref]
		return sha, sha != ""
	}
	var matched string
	matches := 0
	for _, full := range []string{
		"refs/tags/" + ref,
		"refs/heads/" + ref,
		"refs/remotes/" + ref,
		"refs/remotes/" + ref + "/HEAD",
	} {
		if sha := s.commits[full]; sha != "" {
			matched = sha
			matches++
		}
	}
	if matches != 1 {
		return "", false
	}
	return matched, true
}

func (s *repoRefSnapshot) hasRemoteHead() bool {
	if s == nil {
		return false
	}
	return s.symrefs["refs/remotes/origin/HEAD"] != "" || s.symrefs["refs/remotes/upstream/HEAD"] != ""
}

func (s *repoRefSnapshot) resolveDefaultBase() (string, bool) {
	if s == nil {
		return "", false
	}
	for _, ref := range []string{"refs/remotes/origin/HEAD", "refs/remotes/upstream/HEAD"} {
		if resolved := s.symrefs[ref]; resolved != "" {
			return resolved, true
		}
	}
	for _, branch := range []string{"main", "master"} {
		if s.commits["refs/heads/"+branch] != "" {
			return branch, true
		}
	}
	return "", false
}

func (s *repoRefSnapshot) matchesWorktree(wt Info) bool {
	if s == nil || wt.Branch == "" || wt.Branch == "(detached)" || wt.Commit == "" {
		return false
	}
	return s.commits["refs/heads/"+wt.Branch] == wt.Commit
}

func (c *Client) resolveWorktreeDiffBase(
	snap *repoRefSnapshot,
	wtPath, branch, override string,
) (string, bool) {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return trimmed, true
	}
	if strings.TrimSpace(wtPath) == "" {
		return "", false
	}
	if snap == nil || branch == "" || branch == "(detached)" || snap.commits["refs/heads/"+branch] == "" {
		return "", false
	}
	if up := c.getGitOutput(
		wtPath,
		"--no-optional-locks",
		"rev-parse",
		"--abbrev-ref",
		"--symbolic-full-name",
		"@{upstream}",
	); up != "" {
		return up, true
	}
	if c.repoDir != c.worktreeRoot && !snap.hasRemoteHead() {
		return "", false
	}
	short, ok := snap.resolveDefaultBase()
	if !ok {
		return "", false
	}
	for _, ref := range diffBaseCandidates(short) {
		if snap.commits["refs/remotes/"+ref] != "" {
			return ref, true
		}
	}
	return short, true
}
