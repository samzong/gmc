package worktree

import (
	"strings"
	"sync"
)

type ListDetail struct {
	Status   string
	DiffStat *DiffStat
}

func (c *Client) ListDetails(worktrees []Info, diffBase string) ([]ListDetail, error) {
	details := make([]ListDetail, len(worktrees))
	errs := make([]error, len(worktrees))
	if len(worktrees) == 0 {
		return details, nil
	}
	explicitBase := strings.TrimSpace(diffBase) != ""
	snap := c.repoRefsCached()
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(8, len(worktrees)) {
		workers.Go(func() {
			for i := range jobs {
				wt := worktrees[i]
				status := wt.Status
				if status == "" {
					status = c.GetWorktreeStatus(wt.Path)
				}
				details[i].Status = status
				if status == "missing" && !explicitBase {
					continue
				}
				stat, err := c.resolveWorktreeDetailDiff(wt, status, diffBase, explicitBase, snap)
				if err == nil {
					details[i].DiffStat = &stat
				}
				if explicitBase {
					errs[i] = err
				}
			}
		})
	}
	for i := range worktrees {
		jobs <- i
	}
	close(jobs)
	workers.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return details, nil
}

func (c *Client) resolveWorktreeDetailDiff(
	wt Info,
	status string,
	diffBase string,
	explicitBase bool,
	snap *repoRefSnapshot,
) (DiffStat, error) {
	matchedSnap := snap.matchesWorktree(wt)
	var (
		base string
		err  error
	)
	if matchedSnap {
		if resolved, ok := c.resolveWorktreeDiffBase(snap, wt.Path, wt.Branch, diffBase); ok {
			base = resolved
		}
	}
	if base == "" {
		base, err = c.ResolveDiffBaseForWorktree(wt.Path, diffBase)
		if err != nil {
			return DiffStat{}, err
		}
	}
	if !explicitBase && matchedSnap {
		if baseSHA, ok := snap.refCommit(base); ok {
			if status == "clean" && wt.Commit == baseSHA {
				return DiffStat{Base: base}, nil
			}
			if status == "clean" {
				if stat, cleanErr := c.worktreeCleanDiffStat(wt.Path, base, baseSHA, wt.Commit); cleanErr == nil {
					return stat, nil
				}
			}
			if wt.Commit == baseSHA {
				return c.worktreeDirtyDiffStat(wt.Path, base, baseSHA)
			}
		}
	}
	return c.WorktreeDiffStat(wt.Path, base)
}
