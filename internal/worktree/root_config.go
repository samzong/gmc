package worktree

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const codexRootLockReason = "gmc: preserve worktree on an unavailable Codex root"
const globalRootLockReason = "gmc: preserve worktree on an unavailable global root"

func (c *Client) globalWorktreeDirectory() (string, string, error) {
	c.rootOnce.Do(func() {
		if err := c.ensureInit(); err != nil {
			c.globalRootErr = err
			return
		}
		c.globalRoot, c.globalRelative, c.globalRootErr = c.loadGlobalWorktreeDirectory()
	})
	return c.globalRoot, c.globalRelative, c.globalRootErr
}

func (c *Client) loadGlobalWorktreeDirectory() (string, string, error) {
	cfg, _, err := c.LoadGlobalSharedConfig()
	if err != nil {
		return "", "", err
	}
	if cfg.Root == "" {
		return "", "", nil
	}
	root := cfg.Root
	if root == "~" || strings.HasPrefix(root, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
		if root == "~" {
			root = home
		} else {
			root = filepath.Join(home, strings.TrimPrefix(root, "~/"))
		}
	}
	if !filepath.IsAbs(root) {
		return "", "", fmt.Errorf("worktree.root must be an absolute path: %s", root)
	}
	owner := remoteOwner(c.getGitOutput(c.repoDir, "remote", "get-url", "origin"))
	if owner == "" {
		owner = filepath.Base(filepath.Dir(c.worktreeRoot))
	}
	if !safeDirectoryComponent(owner) {
		return "", "", fmt.Errorf("invalid worktree owner directory: %q", owner)
	}
	return filepath.Clean(root), filepath.Join(owner, filepath.Base(c.worktreeRoot)), nil
}

func remoteOwner(remote string) string {
	var path string
	if strings.Contains(remote, "://") {
		parsed, err := url.Parse(remote)
		if err != nil || parsed.Hostname() == "" || parsed.Scheme == "file" {
			return ""
		}
		path = parsed.Path
	} else {
		host, rest, ok := strings.Cut(remote, ":")
		if !ok || host == "" || strings.ContainsAny(host, "/\\") {
			return ""
		}
		path = rest
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) != 2 || !safeDirectoryComponent(parts[0]) ||
		!safeDirectoryComponent(strings.TrimSuffix(parts[1], ".git")) {
		return ""
	}
	return parts[0]
}

func safeDirectoryComponent(value string) bool {
	return value != "" && value != "." && value != ".." && !strings.ContainsAny(value, "/\\\x00\r\n")
}

func (c *Client) newWorktreePath(dirName, fallback string) (string, string, string, error) {
	if c.codexRoot != nil {
		path, err := c.codexWorktreePath(dirName)
		return path, codexRootLockReason, "", err
	}
	root, relative, err := c.globalWorktreeDirectory()
	if err != nil || root == "" {
		return fallback, "", "", err
	}
	directory, err := os.OpenRoot(root)
	if os.IsNotExist(err) {
		warning := fmt.Sprintf("Warning: worktree root %s is unavailable; using the repository's default location", root)
		return fallback, "", warning, nil
	}
	if err != nil {
		return "", "", "", fmt.Errorf("open worktree root: %w", err)
	}
	defer directory.Close()
	if err := directory.MkdirAll(relative, 0o755); err != nil {
		return "", "", "", fmt.Errorf("create worktree parent directories: %w", err)
	}
	return filepath.Join(root, relative, filepath.Base(c.worktreeRoot)+"--"+dirName), globalRootLockReason, "", nil
}

func (c *Client) codexWorktreePath(dirName string) (string, error) {
	root := filepath.Clean(*c.codexRoot)
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("--codex-root requires an absolute path: %q", root)
	}
	repo := filepath.Base(c.worktreeRoot)
	if !safeDirectoryComponent(dirName) || !safeDirectoryComponent(repo) {
		return "", fmt.Errorf("invalid Codex worktree path components: %q, %q", dirName, repo)
	}
	directory, err := os.OpenRoot(root)
	if err != nil {
		return "", fmt.Errorf("open Codex worktree root: %w", err)
	}
	defer directory.Close()
	if err := directory.Mkdir(dirName, 0o755); err != nil {
		if !os.IsExist(err) {
			return "", fmt.Errorf("create Codex worktree parent: %w", err)
		}
		info, err := directory.Lstat(dirName)
		if err != nil || !info.IsDir() {
			return "", fmt.Errorf("expected a directory at %s", filepath.Join(root, dirName))
		}
	}
	path := filepath.Join(root, dirName, repo)
	if _, err := directory.Lstat(filepath.Join(dirName, repo)); !os.IsNotExist(err) {
		if err != nil {
			return "", err
		}
		return path, fmt.Errorf("directory already exists: %s", path)
	}
	return path, nil
}

func (c *Client) isManagedWorktree(wt Info) bool {
	return pathWithin(c.searchRoot, wt.Path) || c.IsGlobalWorktree(wt)
}

func (c *Client) IsGlobalWorktree(wt Info) bool {
	if wt.managedLock() {
		return true
	}
	if err := c.ensureInit(); err != nil {
		return false
	}
	root, relative, err := c.globalWorktreeDirectory()
	if err != nil || root == "" {
		return false
	}
	parent := filepath.Join(root, relative)
	return samePath(filepath.Dir(wt.Path), parent) &&
		strings.HasPrefix(filepath.Base(wt.Path), filepath.Base(c.worktreeRoot)+"--")
}

func unavailableGlobalWorktreeMessage(wt Info) string {
	path := wt.Path
	root := filepath.Dir(filepath.Dir(path))
	if wt.LockReason != codexRootLockReason {
		root = filepath.Dir(root)
	}
	return fmt.Sprintf("worktree directory is unavailable: %s; keeping its Git metadata; reconnect %s and retry",
		path, root)
}
