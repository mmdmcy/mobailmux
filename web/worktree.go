package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	managedWorktreesDirName = ".mbx-worktrees"
	worktreeIncludeFileName = ".worktreeinclude"
	maxWorktreeIncludeFiles = 64
	maxWorktreeIncludeBytes = 10 * 1024 * 1024
)

var (
	safeBranchRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/-]{0,63}$`)
	slugStripRe  = regexp.MustCompile(`[^a-z0-9]+`)
)

// WorktreeStatus describes the live git state of a session's managed worktree.
type WorktreeStatus struct {
	Exists          bool   `json:"exists"`
	Managed         bool   `json:"managed"`
	Path            string `json:"path"`
	RepoRoot        string `json:"repo_root"`
	Branch          string `json:"branch"`
	Dirty           bool   `json:"dirty"`
	UnmergedCommits int    `json:"unmerged_commits"`
	Clean           bool   `json:"clean"`
}

func isGitDir(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(path, ".git"))
	return err == nil
}

func gitRun(ctx context.Context, dir string, args ...string) (string, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	qctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	fullArgs := make([]string, 0, len(args)+2)
	if dir != "" {
		fullArgs = append(fullArgs, "-C", dir)
	}
	fullArgs = append(fullArgs, args...)
	cmd := filteredCommand(qctx, "git", fullArgs...)
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), err
}

// resolveGitRepoRoot returns the canonical main worktree root for any path inside a git repository.
func resolveGitRepoRoot(ctx context.Context, cwd string) (string, error) {
	top, _, err := gitRun(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil || top == "" {
		return "", errors.New("selected folder is not a git repository")
	}
	out, _, err := gitRun(ctx, cwd, "worktree", "list", "--porcelain")
	if err == nil {
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "worktree ") {
				first := strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
				if first != "" {
					if canon, cerr := canonicalPath(first); cerr == nil {
						return canon, nil
					}
					return first, nil
				}
			}
		}
	}
	if canon, cerr := canonicalPath(top); cerr == nil {
		return canon, nil
	}
	return top, nil
}

func gitHasHeadCommit(ctx context.Context, repoRoot string) bool {
	_, _, err := gitRun(ctx, repoRoot, "rev-parse", "--verify", "--quiet", "HEAD")
	return err == nil
}

func shortRandomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func slugifyBranchPiece(raw string, maxLen int) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = slugStripRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > maxLen {
		s = strings.TrimRight(s[:maxLen], "-")
	}
	return s
}

func sanitizeWorktreeBranch(raw, title string) (string, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if piece := slugifyBranchPiece(title, 28); piece != "" {
			return "wt/" + piece + "-" + shortRandomHex(2), true, nil
		}
		return "wt/" + shortRandomHex(4), true, nil
	}
	if !safeBranchRe.MatchString(raw) ||
		strings.Contains(raw, "..") ||
		strings.Contains(raw, "//") ||
		strings.Contains(raw, "@{") ||
		strings.HasPrefix(raw, "/") ||
		strings.HasSuffix(raw, "/") ||
		strings.HasSuffix(raw, ".") ||
		strings.HasSuffix(raw, ".lock") {
		return "", false, errors.New("invalid git branch name")
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return "", false, errors.New("invalid git branch name")
		}
	}
	return raw, false, nil
}

func worktreeDirSlug(branch string) string {
	s := strings.ReplaceAll(branch, "/", "-")
	s = slugifyBranchPiece(s, 48)
	if s == "" {
		return "wt-" + shortRandomHex(4)
	}
	return s
}

func worktreeParentDir(repoRoot string, allowedRoots []string, fallbackRoot string) string {
	repoName := filepath.Base(repoRoot)
	if repoName == "" || repoName == "." || repoName == string(filepath.Separator) {
		repoName = "repo"
	}
	parent := filepath.Dir(repoRoot)
	for _, root := range allowedRoots {
		if pathWithin(parent, root) {
			return filepath.Join(parent, managedWorktreesDirName, repoName)
		}
	}
	return filepath.Join(fallbackRoot, repoName)
}

func isManagedWorktreePath(wtPath, repoRoot string, allowedRoots []string, fallbackRoot string) bool {
	if wtPath == "" || repoRoot == "" {
		return false
	}
	canonWT, err := canonicalPath(wtPath)
	if err != nil {
		return false
	}
	canonRepo, err := canonicalPath(repoRoot)
	if err != nil {
		canonRepo = repoRoot
	}
	parentDir := worktreeParentDir(canonRepo, allowedRoots, fallbackRoot)
	if canonParent, err := canonicalPath(parentDir); err == nil {
		parentDir = canonParent
	}
	if canonWT == parentDir {
		return false
	}
	return pathWithin(canonWT, parentDir)
}

func gitBranchExists(ctx context.Context, repoRoot, branch string) bool {
	_, _, err := gitRun(ctx, repoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

func createManagedWorktree(ctx context.Context, repoRoot, requestedBranch, title string, allowedRoots []string, fallbackRoot string) (string, string, error) {
	if !gitHasHeadCommit(ctx, repoRoot) {
		return "", "", errors.New("repository has no commits yet — commit once before creating a worktree")
	}
	branch, autoGenerated, err := sanitizeWorktreeBranch(requestedBranch, title)
	if err != nil {
		return "", "", err
	}
	if _, _, err := gitRun(ctx, repoRoot, "check-ref-format", "--branch", branch); err != nil {
		return "", "", errors.New("invalid git branch name")
	}
	if gitBranchExists(ctx, repoRoot, branch) {
		if !autoGenerated {
			return "", "", fmt.Errorf("branch %q already exists", branch)
		}
		branch = "wt/" + shortRandomHex(4)
	}

	parentDir := worktreeParentDir(repoRoot, allowedRoots, fallbackRoot)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return "", "", fmt.Errorf("create worktree directory: %w", err)
	}

	dirName := worktreeDirSlug(branch)
	wtPath := filepath.Join(parentDir, dirName)
	if _, err := os.Stat(wtPath); err == nil {
		wtPath = filepath.Join(parentDir, dirName+"-"+shortRandomHex(2))
	}

	_, stderr, err := gitRun(ctx, repoRoot, "worktree", "add", "-b", branch, wtPath, "HEAD")
	if err != nil {
		msg := strings.TrimSpace(stderr)
		if msg == "" {
			msg = err.Error()
		}
		return "", "", fmt.Errorf("failed to create git worktree: %s", msg)
	}

	canonWT, err := canonicalPath(wtPath)
	if err != nil {
		canonWT = wtPath
	}
	copyWorktreeIncludes(repoRoot, canonWT)
	return canonWT, branch, nil
}

func copyWorktreeIncludes(repoRoot, wtPath string) {
	incPath := filepath.Join(repoRoot, worktreeIncludeFileName)
	f, err := os.Open(incPath)
	if err != nil {
		return
	}
	defer f.Close()

	canonRepo, err := canonicalPath(repoRoot)
	if err != nil {
		canonRepo = repoRoot
	}
	copied := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if copied >= maxWorktreeIncludeFiles {
			break
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		line = strings.TrimPrefix(line, "./")
		if filepath.IsAbs(line) || strings.Contains(line, "..") {
			continue
		}
		matches, err := filepath.Glob(filepath.Join(canonRepo, filepath.FromSlash(line)))
		if err != nil {
			continue
		}
		for _, m := range matches {
			if copied >= maxWorktreeIncludeFiles {
				break
			}
			info, err := os.Lstat(m)
			if err != nil || !info.Mode().IsRegular() || info.Size() > maxWorktreeIncludeBytes {
				continue
			}
			resolved, err := filepath.EvalSymlinks(m)
			if err != nil || !pathWithin(resolved, canonRepo) {
				continue
			}
			rel, err := filepath.Rel(canonRepo, resolved)
			if err != nil || rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator)) {
				continue
			}
			dst := filepath.Join(wtPath, rel)
			if _, err := os.Stat(dst); err == nil {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				continue
			}
			if copyRegularFile(resolved, dst, info.Mode().Perm()) == nil {
				copied++
			}
		}
	}
}

func copyRegularFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, io.LimitReader(in, maxWorktreeIncludeBytes+1)); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

func rollbackManagedWorktree(ctx context.Context, repoRoot, wtPath, branch string) {
	if repoRoot == "" || wtPath == "" {
		return
	}
	_, _, _ = gitRun(ctx, repoRoot, "worktree", "remove", "--force", wtPath)
	if branch != "" {
		_, _, _ = gitRun(ctx, repoRoot, "branch", "-D", branch)
	}
	pruneEmptyWorktreeParents(wtPath)
}

func pruneEmptyWorktreeParents(wtPath string) {
	repoGroupDir := filepath.Dir(wtPath)
	_ = os.Remove(repoGroupDir)
	containerDir := filepath.Dir(repoGroupDir)
	if filepath.Base(containerDir) == managedWorktreesDirName {
		_ = os.Remove(containerDir)
	}
}

func inspectWorktree(ctx context.Context, sess *Session, allowedRoots []string, fallbackRoot string) WorktreeStatus {
	st := WorktreeStatus{
		Path:     sess.Cwd,
		RepoRoot: sess.RepoRoot,
		Branch:   sess.WorktreeBranch,
	}
	if sess == nil || sess.RepoRoot == "" || sess.WorktreeBranch == "" {
		return st
	}
	st.Managed = isManagedWorktreePath(sess.Cwd, sess.RepoRoot, allowedRoots, fallbackRoot)
	if info, err := os.Stat(sess.Cwd); err == nil && info.IsDir() {
		st.Exists = true
	}
	if !st.Exists {
		return st
	}
	porcelain, _, err := gitRun(ctx, sess.Cwd, "status", "--porcelain")
	if err != nil || porcelain != "" {
		st.Dirty = true
	}
	countStr, _, err := gitRun(ctx, sess.RepoRoot, "rev-list", "--count", "HEAD.."+sess.WorktreeBranch)
	if err != nil {
		// Conservative: if we cannot verify merge status, treat as unmerged so nothing is lost.
		st.UnmergedCommits = 1
	} else if n, perr := strconv.Atoi(strings.TrimSpace(countStr)); perr != nil {
		st.UnmergedCommits = 1
	} else if n > 0 {
		st.UnmergedCommits = n
	}
	st.Clean = st.Exists && st.Managed && !st.Dirty && st.UnmergedCommits == 0
	return st
}

// cleanupManagedWorktreeIfSafe removes a session's managed worktree and branch only
// when it has no uncommitted changes and no unmerged commits relative to repoRoot HEAD.
func cleanupManagedWorktreeIfSafe(ctx context.Context, sess *Session, allowedRoots []string, fallbackRoot string) (removed bool, keptReason string) {
	if sess == nil || sess.RepoRoot == "" || sess.WorktreeBranch == "" {
		return false, ""
	}
	st := inspectWorktree(ctx, sess, allowedRoots, fallbackRoot)
	if !st.Exists {
		_, _, _ = gitRun(ctx, sess.RepoRoot, "worktree", "prune")
		_, _, _ = gitRun(ctx, sess.RepoRoot, "branch", "-d", sess.WorktreeBranch)
		return false, ""
	}
	if !st.Managed {
		return false, "worktree is outside managed folder"
	}
	if st.Dirty {
		return false, "uncommitted changes"
	}
	if st.UnmergedCommits > 0 {
		if st.UnmergedCommits == 1 {
			return false, "1 unmerged commit"
		}
		return false, fmt.Sprintf("%d unmerged commits", st.UnmergedCommits)
	}
	if _, _, err := gitRun(ctx, sess.RepoRoot, "worktree", "remove", sess.Cwd); err != nil {
		return false, "worktree could not be removed cleanly"
	}
	_, _, _ = gitRun(ctx, sess.RepoRoot, "branch", "-d", sess.WorktreeBranch)
	pruneEmptyWorktreeParents(sess.Cwd)
	return true, ""
}

func markWorktreeRemoved(sess *Session) {
	if sess == nil || sess.RepoRoot == "" {
		return
	}
	_, err := os.Stat(sess.Cwd)
	sess.WorktreeRemoved = errors.Is(err, os.ErrNotExist)
}
