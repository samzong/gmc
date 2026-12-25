package worktree

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListDetailsPreservesOrderAndDiffs(t *testing.T) {
	repo := initTestRepo(t)
	client := NewClient(Options{Dir: repo})
	paths := []Info{{Path: repo}, {Path: filepath.Join(t.TempDir(), "missing")}}
	for i, branch := range []string{"one", "two", "three", "four", "five"} {
		path := filepath.Join(t.TempDir(), branch)
		runGit(t, repo, "worktree", "add", "-b", branch, path, "main")
		require.NoError(t, os.WriteFile(filepath.Join(path, "change.txt"), []byte(branch+"\n"), 0o600))
		runGit(t, path, "add", "change.txt")
		paths = append(paths, Info{Path: path})
		if i == 0 {
			runGit(t, path, "commit", "-m", "Add change")
		}
	}
	details, err := client.ListDetails(paths, "")
	require.NoError(t, err)
	require.Len(t, details, len(paths))
	for i, wt := range paths {
		assert.Equal(t, client.GetWorktreeStatus(wt.Path), details[i].Status)
		base, baseErr := client.ResolveDiffBaseForWorktree(wt.Path, "")
		if baseErr != nil {
			assert.Nil(t, details[i].DiffStat)
			continue
		}
		stat, statErr := client.WorktreeDiffStat(wt.Path, base)
		require.NoError(t, statErr)
		require.NotNil(t, details[i].DiffStat)
		assert.Equal(t, stat, *details[i].DiffStat)
	}
	assert.Equal(t, "clean", details[2].Status)
	assert.Equal(t, 1, details[2].DiffStat.Files)
	assert.Equal(t, "1 file changed", details[3].Status)
}

func TestListDetailsExplicitBaseErrorOrder(t *testing.T) {
	client := NewClient(Options{Dir: t.TempDir()})
	paths := []Info{{Path: filepath.Join(t.TempDir(), "first")}, {Path: filepath.Join(t.TempDir(), "second")}}
	_, want := client.WorktreeDiffStat(paths[0].Path, "unknown-base")
	require.Error(t, want)
	_, err := client.ListDetails(paths, "unknown-base")
	require.EqualError(t, err, want.Error())

	details, err := client.ListDetails(nil, "")
	require.NoError(t, err)
	assert.Empty(t, details)
}

func TestListDetailsSnapshotParityWithPopulatedInfo(t *testing.T) {
	repo := initTestRepo(t)
	runGit(t, repo, "remote", "add", "origin", "https://example.com/repo.git")
	runGit(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")

	cleanSame := filepath.Join(t.TempDir(), "clean-same")
	runGit(t, repo, "worktree", "add", "-b", "feat/clean-same", cleanSame, "main")

	cleanAhead := filepath.Join(t.TempDir(), "clean-ahead")
	runGit(t, repo, "worktree", "add", "-b", "feat/clean-ahead", cleanAhead, "main")
	writeFile(t, filepath.Join(cleanAhead, "ahead.txt"), "alpha\nbeta\n")
	commitFiles(t, cleanAhead, "ahead commit", "ahead.txt")

	dirtySame := filepath.Join(t.TempDir(), "dirty-same")
	runGit(t, repo, "worktree", "add", "-b", "feat/dirty-same", dirtySame, "main")
	writeFile(t, filepath.Join(dirtySame, "README.md"), "initial\ndirty\n")

	dirtyAhead := filepath.Join(t.TempDir(), "dirty-ahead")
	runGit(t, repo, "worktree", "add", "-b", "feat/dirty-ahead", dirtyAhead, "main")
	writeFile(t, filepath.Join(dirtyAhead, "committed.txt"), "line1\n")
	commitFiles(t, dirtyAhead, "commit one", "committed.txt")
	writeFile(t, filepath.Join(dirtyAhead, "README.md"), "initial\nextra\n")

	tracked := filepath.Join(t.TempDir(), "tracked-upstream")
	runGit(t, repo, "worktree", "add", "-b", "feat/tracked", tracked, "main")
	writeFile(t, filepath.Join(tracked, "tracked.txt"), "one\n")
	commitFiles(t, tracked, "tracked commit", "tracked.txt")
	runGit(t, tracked, "update-ref", "refs/remotes/origin/feat/tracked", "HEAD")
	runGit(t, tracked, "branch", "--set-upstream-to=origin/feat/tracked")

	staleUp := filepath.Join(t.TempDir(), "stale-upstream")
	runGit(t, repo, "worktree", "add", "-b", "feat/stale", staleUp, "main")
	writeFile(t, filepath.Join(staleUp, "stale.txt"), "one\n")
	commitFiles(t, staleUp, "stale commit", "stale.txt")
	runGit(t, staleUp, "update-ref", "refs/remotes/origin/feat/stale", "HEAD")
	runGit(t, staleUp, "branch", "--set-upstream-to=origin/feat/stale")
	runGit(t, staleUp, "update-ref", "-d", "refs/remotes/origin/feat/stale")

	wtCfg := filepath.Join(t.TempDir(), "wt-config")
	runGit(t, repo, "worktree", "add", "-b", "feat/wt-config", wtCfg, "main")
	writeFile(t, filepath.Join(wtCfg, "cfg.txt"), "one\n")
	commitFiles(t, wtCfg, "cfg commit", "cfg.txt")
	runGit(t, wtCfg, "update-ref", "refs/remotes/origin/feat/wt-config", "HEAD")
	runGit(t, repo, "config", "extensions.worktreeConfig", "true")
	runGit(t, wtCfg, "config", "--worktree", "branch.feat/wt-config.remote", "origin")
	runGit(t, wtCfg, "config", "--worktree", "branch.feat/wt-config.merge", "refs/heads/feat/wt-config")

	attrWt := filepath.Join(t.TempDir(), "attr-ahead")
	runGit(t, repo, "worktree", "add", "-b", "feat/attr-ahead", attrWt, "main")
	writeFile(t, filepath.Join(attrWt, ".gitattributes"), "*.dat binary\n")
	writeFile(t, filepath.Join(attrWt, "blob.dat"), "line1\nline2\n")
	commitFiles(t, attrWt, "binary attr commit", ".gitattributes", "blob.dat")

	client := NewClient(Options{Dir: repo})
	assertListDetailsMatchOracle(t, client)
}

func assertListDetailsMatchOracle(t *testing.T, client *Client) ([]Info, []ListDetail) {
	t.Helper()
	worktrees, err := client.List()
	require.NoError(t, err)
	details, err := client.ListDetails(worktrees, "")
	require.NoError(t, err)
	require.Len(t, details, len(worktrees))
	for i, wt := range worktrees {
		assert.Equal(t, client.GetWorktreeStatus(wt.Path), details[i].Status, wt.Branch)
		base, baseErr := client.ResolveDiffBaseForWorktree(wt.Path, "")
		require.NoError(t, baseErr, wt.Branch)
		want, statErr := client.WorktreeDiffStat(wt.Path, base)
		require.NoError(t, statErr, wt.Branch)
		require.NotNil(t, details[i].DiffStat, wt.Branch)
		assert.Equal(t, want, *details[i].DiffStat, wt.Branch)
	}
	return worktrees, details
}

func TestListDetailsRefEdgeCasesMatchGitOracle(t *testing.T) {
	t.Run("dangling origin HEAD falls over to upstream", func(t *testing.T) {
		repo := initTestRepo(t)
		feat := filepath.Join(t.TempDir(), "feat")
		runGit(t, repo, "worktree", "add", "-b", "feat", feat, "main")
		writeFile(t, filepath.Join(feat, "step.txt"), "one\n")
		commitFiles(t, feat, "step one", "step.txt")
		runGit(t, repo, "update-ref", "refs/remotes/upstream/old", "refs/heads/feat")
		runGit(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/old")
		writeFile(t, filepath.Join(feat, "step.txt"), "one\ntwo\n")
		commitFiles(t, feat, "step two", "step.txt")

		_, details := assertListDetailsMatchOracle(t, NewClient(Options{Dir: repo}))
		assert.Equal(t, "upstream/old", details[1].DiffStat.Base)
	})

	t.Run("ambiguous main ref and remote case variant", func(t *testing.T) {
		repo := initTestRepo(t)
		feat := filepath.Join(t.TempDir(), "feat")
		runGit(t, repo, "worktree", "add", "-b", "feat", feat, "main")
		writeFile(t, filepath.Join(feat, "step.txt"), "one\n")
		commitFiles(t, feat, "feat commit", "step.txt")
		runGit(t, repo, "update-ref", "refs/main", "refs/heads/feat")
		runGit(t, repo, "tag", "-a", "Main", "refs/heads/feat", "-m", "Main tag")
		runGit(t, repo, "update-ref", "refs/remotes/origin/Feat", "refs/heads/feat")

		client := NewClient(Options{Dir: repo})
		worktrees, _ := assertListDetailsMatchOracle(t, client)
		targets := client.reviewTargets(worktrees)
		assert.Equal(t, client.branchPushedToOrigin("feat"), targets["feat"] != "")
	})
}
