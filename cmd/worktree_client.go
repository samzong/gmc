package cmd

import (
	"github.com/samzong/gmc/internal/config"
	"github.com/samzong/gmc/internal/worktree"
	"github.com/spf13/cobra"
)

func newWorktreeClient() *worktree.Client {
	return worktree.NewClient(worktreeClientOptions())
}

func newWorktreeCreationClient(cmd *cobra.Command) *worktree.Client {
	opts := worktreeClientOptions()
	if cmd.Flags().Changed("codex-root") {
		root, _ := cmd.Flags().GetString("codex-root")
		opts.CodexRoot = &root
	}
	return worktree.NewClient(opts)
}

func worktreeClientOptions() worktree.Options {
	opts := worktree.Options{Verbose: verbose || debug, GlobalConfigPath: config.FilePath()}
	if outputFormat() == "json" {
		opts.HookOutput = errWriter()
	}
	return opts
}
