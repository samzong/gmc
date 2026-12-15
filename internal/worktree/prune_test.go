package worktree

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGhPRStates_ParsesBatchResponse(t *testing.T) {
	prs := []githubReviewInfo{
		{Number: 10, State: "MERGED", HeadRefName: "feat-a"},
		{Number: 11, State: "OPEN", HeadRefName: "feat-b"},
		{Number: 12, State: "CLOSED", HeadRefName: "feat-c"},
	}
	data, _ := json.Marshal(prs)

	stubPRResponse(t, data, nil)

	m, err := ghPRStates("/tmp", nil, nil)
	require.NoError(t, err)
	require.Len(t, m, 3)
	assert.Equal(t, prs[0], m["feat-a"])
	assert.Equal(t, "OPEN", m["feat-b"].State)
	assert.Equal(t, "CLOSED", m["feat-c"].State)
}

func TestGhPRStates_NormalizesCase(t *testing.T) {
	data := `[{"number":1,"state":"merged","headRefName":"br"}]`

	stubPRResponse(t, []byte(data), nil)

	m, err := ghPRStates("/tmp", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "MERGED", m["br"].State)
}

func TestGhPRStates_EmptyResponse(t *testing.T) {
	stubPRResponse(t, []byte("[]"), nil)

	m, err := ghPRStates("/tmp", nil, nil)
	require.NoError(t, err)
	assert.Len(t, m, 0)
}

func TestGhPRStates_OpenPRPreventsPruning(t *testing.T) {
	data := `[{"number":2,"state":"MERGED","headRefName":"br"},{"number":1,"state":"OPEN","headRefName":"br"}]`

	stubPRResponse(t, []byte(data), nil)

	m, err := ghPRStates("/tmp", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, m["br"].Number)
}

func TestPrunePRAware_DecisionMatrix(t *testing.T) {
	repoDir := initTestRepo(t)

	branches := []struct {
		name    string
		prState string
	}{
		{"feat-merged", "MERGED"},
		{"feat-open", "OPEN"},
		{"feat-closed", "CLOSED"},
		{"feat-nopr", ""},
	}

	for _, b := range branches {
		wtDir := filepath.Join(repoDir, b.name)
		runGit(t, repoDir, "worktree", "add", "-b", b.name, wtDir, "main")
	}

	data, _ := json.Marshal([]githubReviewInfo{
		{Number: 10, State: "MERGED", HeadRefName: "feat-merged",
			HeadRefOid: strings.TrimSpace(runGit(t, repoDir, "rev-parse", "feat-merged"))},
		{Number: 11, State: "OPEN", HeadRefName: "feat-open"},
		{Number: 12, State: "CLOSED", HeadRefName: "feat-closed"},
	})

	stubPRResponse(t, data, nil)

	t.Chdir(repoDir)

	client := NewClient(Options{})
	result, err := client.Prune(PruneOptions{DryRun: true, PRAware: true})
	require.NoError(t, err)

	entryMap := make(map[string]PruneEntry)
	for _, e := range result.PruneEntries {
		entryMap[e.Branch] = e
	}

	tests := []struct {
		branch     string
		wantAction string
		wantPRNum  int
	}{
		{"feat-merged", "would_remove", 10},
		{"feat-open", "skipped", 11},
		{"feat-closed", "skipped", 12},
		{"feat-nopr", "skipped", 0},
	}

	for _, tt := range tests {
		e, ok := entryMap[tt.branch]
		if !ok {
			t.Errorf("missing entry for %s", tt.branch)
			continue
		}
		assert.Equal(t, tt.wantAction, e.Action)
		assert.Equal(t, tt.wantPRNum, e.PRNum)
	}
}

func TestPrunePRAware_GhFailure(t *testing.T) {
	repoDir := initTestRepo(t)

	wtDir := filepath.Join(repoDir, "feat-x")
	runGit(t, repoDir, "worktree", "add", "-b", "feat-x", wtDir, "main")

	stubPRResponse(t, nil, errors.New("auth required"))

	t.Chdir(repoDir)

	client := NewClient(Options{})
	_, err := client.Prune(PruneOptions{PRAware: true})
	require.Error(t, err)
}

func TestPrunePRAware_DirtyWorktree(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%t", force), func(t *testing.T) {
			repo := initTestRepo(t)
			wt := filepath.Join(repo, "feat-dirty")
			runGit(t, repo, "worktree", "add", "-b", "feat-dirty", wt, "main")
			writeFile(t, filepath.Join(wt, "dirty.txt"), "staged")
			commitFiles(t, wt, "add file", "dirty.txt")
			writeFile(t, filepath.Join(wt, "dirty.txt"), "modified after commit")
			head := strings.TrimSpace(runGit(t, wt, "rev-parse", "HEAD"))
			data := fmt.Appendf(nil, `[{"number":1,"state":"MERGED","headRefName":"feat-dirty","headRefOid":%q}]`, head)
			stubPRResponse(t, data, nil)
			t.Chdir(repo)
			client := NewClient(Options{})
			result, err := client.Prune(PruneOptions{PRAware: true, Force: force})
			require.NoError(t, err)
			require.Len(t, result.PruneEntries, 1)
			if force {
				assert.Equal(t, "removed", result.PruneEntries[0].Action)
				assertMissing(t, wt)
				assert.False(t, branchExists(t, client, repo, "feat-dirty"))
			} else {
				assert.Equal(t, "skipped", result.PruneEntries[0].Action)
				assert.DirExists(t, wt)
			}
		})
	}
}

func branchExists(t *testing.T, client *Client, repoDir, branch string) bool {
	t.Helper()
	_, err := client.runner.Run("-C", repoDir, "rev-parse", "--verify", "refs/heads/"+branch)
	return err == nil
}

func setupOrphanBranchRepo(t *testing.T) string {
	t.Helper()
	repoDir := initTestRepo(t)

	runGit(t, repoDir, "branch", "orphan-merged", "main")
	runGit(t, repoDir, "checkout", "-q", "orphan-merged")
	writeFile(t, filepath.Join(repoDir, "merged.txt"), "merged")
	commitFiles(t, repoDir, "merged work", ".")
	runGit(t, repoDir, "checkout", "-q", "main")
	runGit(t, repoDir, "merge", "--no-ff", "-m", "merge orphan", "orphan-merged")

	runGit(t, repoDir, "branch", "orphan-unmerged", "main")
	runGit(t, repoDir, "checkout", "-q", "orphan-unmerged")
	writeFile(t, filepath.Join(repoDir, "unmerged.txt"), "unmerged")
	commitFiles(t, repoDir, "unmerged work", ".")
	runGit(t, repoDir, "checkout", "-q", "main")

	return repoDir
}

func TestPruneBranches_Classic(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts PruneOptions
	}{
		{"remove merged orphan", PruneOptions{Branches: true}},
		{"dry run", PruneOptions{Branches: true, DryRun: true}},
		{"ignore orphans", PruneOptions{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := setupOrphanBranchRepo(t)
			t.Chdir(repo)
			client := NewClient(Options{})
			result, err := client.Prune(tc.opts)
			require.NoError(t, err)
			if tc.opts.Branches {
				require.Len(t, result.Candidates, 1)
				assert.Equal(t, "orphan-merged", result.Candidates[0].Branch)
				assert.Empty(t, result.Candidates[0].Name)
			} else {
				assert.Empty(t, result.Candidates)
			}
			assert.Equal(t, !tc.opts.Branches || tc.opts.DryRun, branchExists(t, client, repo, "orphan-merged"))
			assert.True(t, branchExists(t, client, repo, "orphan-unmerged"))
			assert.True(t, branchExists(t, client, repo, "main"))
		})
	}
}

func TestPruneBranches_PRAwareDeletesMergedOrphan(t *testing.T) {
	repoDir := setupOrphanBranchRepo(t)

	wtDir := filepath.Join(repoDir, "feat-wt")
	runGit(t, repoDir, "worktree", "add", "-b", "feat-wt", wtDir, "main")

	data, _ := json.Marshal([]githubReviewInfo{
		{Number: 20, State: "MERGED", HeadRefName: "orphan-unmerged",
			HeadRefOid: strings.TrimSpace(runGit(t, repoDir, "rev-parse", "orphan-unmerged"))},
		{Number: 21, State: "OPEN", HeadRefName: "feat-wt"},
	})
	stubPRResponse(t, data, nil)

	t.Chdir(repoDir)

	client := NewClient(Options{})
	result, err := client.Prune(PruneOptions{Branches: true, PRAware: true})
	require.NoError(t, err)

	entries := make(map[string]PruneEntry)
	for _, e := range result.PruneEntries {
		entries[e.Branch] = e
	}
	assert.Equal(t, "removed", entries["orphan-unmerged"].Action)
	assert.Empty(t, entries["orphan-unmerged"].Name)
	assert.Equal(t, "skipped", entries["orphan-merged"].Action)
	assert.Equal(t, "no PR found", entries["orphan-merged"].Reason)
	assert.Equal(t, "skipped", entries["feat-wt"].Action)
	assert.Equal(t, filepath.Join(filepath.Base(repoDir), "feat-wt"), entries["feat-wt"].Name)
	assert.False(t, branchExists(t, client, repoDir, "orphan-unmerged"))
	assert.True(t, branchExists(t, client, repoDir, "orphan-merged"))
}

func TestIsBranchMerged(t *testing.T) {
	repoDir := initTestRepo(t)

	runGit(t, repoDir, "checkout", "-b", "feature")
	writeFile(t, filepath.Join(repoDir, "feature.txt"), "feature")
	commitFiles(t, repoDir, "feature", ".")
	runGit(t, repoDir, "checkout", "main")
	runGit(t, repoDir, "merge", "--no-ff", "-m", "merge feature", "feature")

	client := NewClient(Options{})
	merged, err := client.isBranchMerged(repoDir, "feature", "main")
	require.NoError(t, err)
	assert.True(t, merged)

	runGit(t, repoDir, "checkout", "-b", "wip")
	writeFile(t, filepath.Join(repoDir, "wip.txt"), "wip")
	commitFiles(t, repoDir, "wip", ".")
	runGit(t, repoDir, "checkout", "main")

	merged, err = client.isBranchMerged(repoDir, "wip", "main")
	require.NoError(t, err)
	assert.False(t, merged)
}

func TestPrune_RemovesMergedWorktreeAndBranch(t *testing.T) {
	repoDir := initTestRepo(t)

	worktreeDir := filepath.Join(repoDir, "feature-wt")
	runGit(t, repoDir, "worktree", "add", "-b", "feature", worktreeDir, "main")
	writeFile(t, filepath.Join(worktreeDir, "feature.txt"), "feature")
	commitFiles(t, worktreeDir, "feature", ".")
	runGit(t, repoDir, "merge", "--no-ff", "-m", "merge feature", "feature")

	t.Chdir(repoDir)

	client := NewClient(Options{})
	_, err := client.Prune(PruneOptions{})
	require.NoError(t, err)

	assertMissing(t, worktreeDir)

	if _, err := client.runner.Run("-C", repoDir, "rev-parse", "--verify", "refs/heads/feature"); err == nil {
		t.Error("Expected feature branch to be deleted")
	}
}

func stubPRResponse(t *testing.T, data []byte, err error) {
	t.Helper()
	previous := ghRunFunc
	t.Cleanup(func() { ghRunFunc = previous })
	ghRunFunc = func(string, []string, ...string) ([]byte, error) { return data, err }
}

func TestPruneClientDir_IsolatesRepositories(t *testing.T) {
	for _, bare := range []bool{false, true} {
		t.Run(fmt.Sprintf("bare=%t", bare), func(t *testing.T) {
			cwd := initTestRepoWithBranch(t, "unrelated")
			t.Chdir(cwd)
			roots := []string{}
			clients := []*Client{}
			for i := range 2 {
				base := []string{"main", "master"}[i]
				root := initTestRepoWithBranch(t, base)
				repo := root
				if bare {
					root = initBareLayoutRepo(t)
					repo = filepath.Join(root, ".bare")
					base = "main"
				}
				feature := filepath.Join(root, "feature")
				runGit(t, repo, "worktree", "add", "-b", "feature", feature, base)
				dir, err := filepath.Rel(cwd, root)
				require.NoError(t, err)
				client := NewClient(Options{Dir: dir})
				resolved, err := client.GetWorktreeRoot()
				require.NoError(t, err)
				require.Equal(t, root, resolved)
				roots = append(roots, root)
				clients = append(clients, client)
			}
			for i, client := range clients {
				result, err := client.Prune(PruneOptions{})
				require.NoError(t, err)
				require.Len(t, result.Candidates, 1)
				assert.Equal(t, "feature", result.Candidates[0].Branch)
				assertMissing(t, filepath.Join(roots[i], "feature"))
				if i == 0 {
					assert.DirExists(t, filepath.Join(roots[1], "feature"))
				}
			}
			actualCwd, err := os.Getwd()
			require.NoError(t, err)
			assert.Equal(t, cwd, actualCwd)
			assert.Contains(t, runGit(t, cwd, "branch", "--show-current"), "unrelated")
		})
	}
}

func TestPruneKeepsReusedBranch(t *testing.T) {
	repo := initTestRepo(t)
	old := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
	wt := filepath.Join(physicalTempDir(t), "external")
	runGit(t, repo, "worktree", "add", "-b", "feature", wt)
	runGit(t, wt, "commit", "--allow-empty", "-m", "new work")
	runGit(t, repo, "branch", "orphan", "feature")
	stubPRResponse(t, fmt.Appendf(nil, `[
        {"number":1,"state":"MERGED","headRefName":"feature","headRefOid":%q},
        {"number":2,"state":"MERGED","headRefName":"orphan","headRefOid":%q}
    ]`, old, old), nil)
	client := NewClient(Options{Dir: repo})
	result, err := client.Prune(PruneOptions{Branches: true, PRAware: true, Force: true})
	require.NoError(t, err)
	require.Len(t, result.PruneEntries, 2)
	for _, entry := range result.PruneEntries {
		assert.Equal(t, "skipped", entry.Action)
		assert.True(t, branchExists(t, client, repo, entry.Branch))
	}
	assert.DirExists(t, wt)
}

func TestPrunePreservesNestedWorktree(t *testing.T) {
	repo := initTestRepo(t)
	outer := filepath.Join(physicalTempDir(t), "outer")
	inner := filepath.Join(outer, "inner")
	runGit(t, repo, "worktree", "add", "-b", "outer", outer)
	runGit(t, repo, "worktree", "add", "-b", "inner", inner)
	runGit(t, repo, "worktree", "lock", inner)
	client := NewClient(Options{Dir: repo})
	_, err := client.Prune(PruneOptions{Force: true})
	require.NoError(t, err)
	assert.DirExists(t, inner)
	_, err = client.Remove(outer, RemoveOptions{Force: true})
	require.Error(t, err)
	assert.DirExists(t, inner)
}

func TestPruneIgnoresTagsWithBranchNames(t *testing.T) {
	repo := initTestRepo(t)
	runGit(t, repo, "tag", "feature")
	wt := filepath.Join(physicalTempDir(t), "feature")
	runGit(t, repo, "worktree", "add", "-b", "feature", wt)
	runGit(t, wt, "commit", "--allow-empty", "-m", "unmerged")
	client := NewClient(Options{Dir: repo})
	_, err := client.Prune(PruneOptions{})
	require.NoError(t, err)
	assert.DirExists(t, wt)
}

func TestPruneChecksOpenPRBeyondBatch(t *testing.T) {
	repo := initTestRepo(t)
	runGit(t, repo, "branch", "feature")
	prs := make([]githubReviewInfo, 300)
	prs[0] = githubReviewInfo{Number: 301, State: "MERGED", HeadRefName: "feature",
		HeadRefOid: strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))}
	previous := ghRunFunc
	t.Cleanup(func() { ghRunFunc = previous })
	ghRunFunc = func(_ string, _ []string, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "--head feature") {
			return []byte(`[{"number":1,"state":"OPEN","headRefName":"feature"}]`), nil
		}
		return json.Marshal(prs)
	}
	client := NewClient(Options{Dir: repo})
	_, err := client.Prune(PruneOptions{PRAware: true, Branches: true})
	require.NoError(t, err)
	assert.True(t, branchExists(t, client, repo, "feature"))
}
