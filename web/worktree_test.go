package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initTestGitRepo(t *testing.T, dir string, withCommit bool) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Jane Doe",
			"GIT_AUTHOR_EMAIL=jane@example.com",
			"GIT_COMMITTER_NAME=Jane Doe",
			"GIT_COMMITTER_EMAIL=jane@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	if !withCommit {
		return
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "Initial commit")
}

func TestWorktreeSessionLifecycleAndSafety(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	srv, ts, token, rootDir, _ := newTestServer(t, "", "")
	repoDir := filepath.Join(rootDir, "sample-repo")
	plainDir := filepath.Join(rootDir, "plain-folder")
	emptyRepoDir := filepath.Join(rootDir, "empty-repo")
	initTestGitRepo(t, repoDir, true)
	initTestGitRepo(t, emptyRepoDir, false)
	if err := os.MkdirAll(plainDir, 0o755); err != nil {
		t.Fatalf("mkdir plain: %v", err)
	}

	// Add a gitignored local config + .worktreeinclude with one valid path and one traversal attempt.
	if err := os.WriteFile(filepath.Join(repoDir, ".env.local"), []byte("APP_MODE=dev\n"), 0o600); err != nil {
		t.Fatalf("write .env.local: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte(".env.local\n.worktreeinclude\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".worktreeinclude"), []byte("# copy local dev config\n.env.local\n../escape.txt\n.git/config\n"), 0o644); err != nil {
		t.Fatalf("write .worktreeinclude: %v", err)
	}
	// Commit .gitignore so working tree stays clean.
	cmd := exec.Command("git", "-C", repoDir, "add", ".gitignore")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add .gitignore: %v\n%s", err, out)
	}
	cmd = exec.Command("git", "-C", repoDir, "commit", "-m", "Add gitignore")
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Jane Doe",
		"GIT_AUTHOR_EMAIL=jane@example.com",
		"GIT_COMMITTER_NAME=Jane Doe",
		"GIT_COMMITTER_EMAIL=jane@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit .gitignore: %v\n%s", err, out)
	}
	_ = srv

	doReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("encode body: %v", err)
			}
		}
		req, err := http.NewRequest(method, ts.URL+path, &buf)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp
	}

	// 1. /api/meta marks git repos with is_git=true and plain folders with is_git=false.
	resp := doReq(http.MethodGet, "/api/meta", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("meta status=%d", resp.StatusCode)
	}
	var meta struct {
		WorkspaceGroups []WorkspaceGroup `json:"workspace_groups"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		t.Fatalf("decode meta: %v", err)
	}
	resp.Body.Close()
	isGitByName := make(map[string]bool)
	for _, g := range meta.WorkspaceGroups {
		for _, it := range g.Items {
			isGitByName[it.Name] = it.IsGit
		}
	}
	if !isGitByName["sample-repo"] {
		t.Fatalf("expected sample-repo is_git=true, got %+v", isGitByName)
	}
	if isGitByName["plain-folder"] {
		t.Fatalf("expected plain-folder is_git=false")
	}

	// 2. Refused cases: non-git folder, unborn repo, invalid branch, external_id + worktree.
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"non-git", map[string]any{"harness": "agy", "cwd": plainDir, "worktree": true}},
		{"empty-repo", map[string]any{"harness": "agy", "cwd": emptyRepoDir, "worktree": true}},
		{"bad-branch", map[string]any{"harness": "agy", "cwd": repoDir, "worktree": true, "worktree_branch": "../bad"}},
		{"resume-with-worktree", map[string]any{"harness": "agy", "cwd": repoDir, "worktree": true, "external_id": "abc-123"}},
	} {
		r := doReq(http.MethodPost, "/api/sessions", tc.body)
		r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: status=%d want 400", tc.name, r.StatusCode)
		}
	}

	// 3. Create managed worktree session (auto branch + .worktreeinclude copied).
	resp = doReq(http.MethodPost, "/api/sessions", map[string]any{
		"harness":  "agy",
		"cwd":      repoDir,
		"title":    "Fix Login Bug",
		"worktree": true,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create worktree session status=%d", resp.StatusCode)
	}
	var sess1 Session
	if err := json.NewDecoder(resp.Body).Decode(&sess1); err != nil {
		t.Fatalf("decode sess1: %v", err)
	}
	resp.Body.Close()

	if sess1.RepoRoot == "" || sess1.WorktreeBranch == "" {
		t.Fatalf("expected repo_root and worktree_branch populated, got %+v", sess1)
	}
	if !strings.HasPrefix(sess1.WorktreeBranch, "wt/fix-login-bug-") {
		t.Fatalf("unexpected auto branch name %q", sess1.WorktreeBranch)
	}
	if !strings.Contains(sess1.Cwd, managedWorktreesDirName) {
		t.Fatalf("expected worktree under %s, got %s", managedWorktreesDirName, sess1.Cwd)
	}
	envData, err := os.ReadFile(filepath.Join(sess1.Cwd, ".env.local"))
	if err != nil || string(envData) != "APP_MODE=dev\n" {
		t.Fatalf("expected .env.local copied via .worktreeinclude, err=%v data=%q", err, string(envData))
	}

	// .mbx-worktrees must not leak into /api/meta workspace discovery.
	resp = doReq(http.MethodGet, "/api/meta", nil)
	var metaAfter struct {
		Dirs []string `json:"dirs"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&metaAfter)
	resp.Body.Close()
	for _, d := range metaAfter.Dirs {
		if strings.Contains(d, managedWorktreesDirName) {
			t.Fatalf("managed worktrees dir leaked into meta.dirs: %s", d)
		}
	}

	// 4. Inspect worktree status: clean initially.
	resp = doReq(http.MethodGet, "/api/sessions/"+sess1.ID+"/worktree", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get worktree status=%d", resp.StatusCode)
	}
	var st WorktreeStatus
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if !st.Exists || !st.Managed || st.Dirty || st.UnmergedCommits != 0 || !st.Clean {
		t.Fatalf("expected clean managed worktree, got %+v", st)
	}

	// 5. Deleting clean worktree session removes both the worktree directory and branch.
	resp = doReq(http.MethodDelete, "/api/sessions/"+sess1.ID+"?empty_only=1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete clean worktree status=%d", resp.StatusCode)
	}
	var delResp map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&delResp)
	resp.Body.Close()
	if delResp["worktree_removed"] != true {
		t.Fatalf("expected worktree_removed=true, got %+v", delResp)
	}
	if _, err := os.Stat(sess1.Cwd); !os.IsNotExist(err) {
		t.Fatalf("expected clean worktree dir removed, stat err=%v", err)
	}
	if gitBranchExists(t.Context(), sess1.RepoRoot, sess1.WorktreeBranch) {
		t.Fatalf("expected clean worktree branch deleted")
	}

	// 6. Create second worktree session with custom branch, make it dirty -> delete must KEEP it safely.
	resp = doReq(http.MethodPost, "/api/sessions", map[string]any{
		"harness":         "agy",
		"cwd":             repoDir,
		"worktree":        true,
		"worktree_branch": "feat/keep-me",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create sess2 status=%d", resp.StatusCode)
	}
	var sess2 Session
	_ = json.NewDecoder(resp.Body).Decode(&sess2)
	resp.Body.Close()

	// Duplicate custom branch must be rejected.
	dupResp := doReq(http.MethodPost, "/api/sessions", map[string]any{
		"harness":         "agy",
		"cwd":             repoDir,
		"worktree":        true,
		"worktree_branch": "feat/keep-me",
	})
	dupResp.Body.Close()
	if dupResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate branch status=%d want 400", dupResp.StatusCode)
	}

	if err := os.WriteFile(filepath.Join(sess2.Cwd, "draft.txt"), []byte("unsaved work\n"), 0o644); err != nil {
		t.Fatalf("write draft: %v", err)
	}

	resp = doReq(http.MethodDelete, "/api/sessions/"+sess2.ID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete dirty worktree session status=%d", resp.StatusCode)
	}
	delResp = map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&delResp)
	resp.Body.Close()
	if delResp["worktree_kept"] != true || delResp["worktree_reason"] != "uncommitted changes" {
		t.Fatalf("expected dirty worktree kept, got %+v", delResp)
	}
	if _, err := os.Stat(filepath.Join(sess2.Cwd, "draft.txt")); err != nil {
		t.Fatalf("expected dirty worktree file preserved: %v", err)
	}

	// 7. Create third worktree, commit on its branch (unmerged) -> delete must KEEP it safely.
	resp = doReq(http.MethodPost, "/api/sessions", map[string]any{
		"harness":         "agy",
		"cwd":             repoDir,
		"worktree":        true,
		"worktree_branch": "feat/unmerged",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create sess3 status=%d", resp.StatusCode)
	}
	var sess3 Session
	_ = json.NewDecoder(resp.Body).Decode(&sess3)
	resp.Body.Close()

	if err := os.WriteFile(filepath.Join(sess3.Cwd, "feature.txt"), []byte("committed work\n"), 0o644); err != nil {
		t.Fatalf("write feature: %v", err)
	}
	for _, args := range [][]string{{"add", "feature.txt"}, {"commit", "-m", "Add feature"}} {
		c := exec.Command("git", append([]string{"-C", sess3.Cwd}, args...)...)
		c.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Jane Doe",
			"GIT_AUTHOR_EMAIL=jane@example.com",
			"GIT_COMMITTER_NAME=Jane Doe",
			"GIT_COMMITTER_EMAIL=jane@example.com",
		)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	resp = doReq(http.MethodDelete, "/api/sessions/"+sess3.ID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete unmerged worktree session status=%d", resp.StatusCode)
	}
	delResp = map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&delResp)
	resp.Body.Close()
	if delResp["worktree_kept"] != true || delResp["worktree_reason"] != "1 unmerged commit" {
		t.Fatalf("expected unmerged worktree kept, got %+v", delResp)
	}

	// 8. When a session's worktree is removed externally (e.g. after landing), GET /api/sessions marks worktree_removed and POST /send returns 410.
	resp = doReq(http.MethodPost, "/api/sessions", map[string]any{
		"harness":  "agy",
		"cwd":      repoDir,
		"worktree": true,
	})
	var sess4 Session
	_ = json.NewDecoder(resp.Body).Decode(&sess4)
	resp.Body.Close()

	rollbackManagedWorktree(t.Context(), sess4.RepoRoot, sess4.Cwd, sess4.WorktreeBranch)

	resp = doReq(http.MethodGet, "/api/sessions", nil)
	var listResp struct {
		Sessions []Session `json:"sessions"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&listResp)
	resp.Body.Close()
	foundRemoved := false
	for _, s := range listResp.Sessions {
		if s.ID == sess4.ID && s.WorktreeRemoved {
			foundRemoved = true
		}
	}
	if !foundRemoved {
		t.Fatalf("expected sess4 worktree_removed=true in list")
	}

	sendResp := doReq(http.MethodPost, "/api/sessions/"+sess4.ID+"/send", map[string]any{"text": "hello"})
	var errBody map[string]string
	_ = json.NewDecoder(sendResp.Body).Decode(&errBody)
	sendResp.Body.Close()
	if sendResp.StatusCode != http.StatusGone || !strings.Contains(errBody["error"], "worktree was removed") {
		t.Fatalf("expected 410 Gone with worktree removed error, got status=%d body=%+v", sendResp.StatusCode, errBody)
	}
}

func TestWorktreeFallbackRootAllowsFilesAndCwd(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	// Repo itself IS the sole allowed root (so its parent is outside allowed roots).
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "solo-repo")
	initTestGitRepo(t, repoDir, true)
	dataDir := filepath.Join(tmp, "mbx-web")

	tok, _, err := loadOrCreateToken(filepath.Join(tmp, "web.token"), true)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := newTokenAuth(tok)
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := newSessionStore(dataDir, []string{repoDir})
	if err != nil {
		t.Fatal(err)
	}
	uploads, err := newUploadStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	srv := &server{
		auth:     auth,
		sessions: sessions,
		uploads:  uploads,
		runs:     newRunManager(),
		agyBase:  filepath.Join(tmp, "agy-base"),
		grokHome: filepath.Join(tmp, "grok-home"),
	}
	ts := httptest.NewServer(srv.handler())
	defer ts.Close()

	body, _ := json.Marshal(map[string]any{
		"harness":  "agy",
		"cwd":      repoDir,
		"worktree": true,
	})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/sessions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create worktree in fallback root: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", resp.StatusCode)
	}
	var sess Session
	if err := json.NewDecoder(resp.Body).Decode(&sess); err != nil {
		t.Fatalf("decode sess: %v", err)
	}
	if !strings.Contains(sess.Cwd, "mbx-web-worktrees") {
		t.Fatalf("expected fallback worktree dir, got %s", sess.Cwd)
	}
	// Verify file preview works for a file inside the fallback worktree.
	previewReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/files/preview?path="+filepath.Join(sess.Cwd, "README.md"), nil)
	previewReq.Header.Set("Authorization", "Bearer "+tok)
	previewResp, err := http.DefaultClient.Do(previewReq)
	if err != nil {
		t.Fatalf("preview request: %v", err)
	}
	previewResp.Body.Close()
	if previewResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for file preview inside fallback worktree, got %d", previewResp.StatusCode)
	}
}
