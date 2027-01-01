package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorkspaceShortcutsDiscoveryCwdAndFileRoots(t *testing.T) {
	tmp := t.TempDir()
	rootDir := filepath.Join(tmp, "repos")
	repoA := filepath.Join(rootDir, "alpha")
	shortcutDir := filepath.Join(tmp, "hidden-vault")
	shortcutSub := filepath.Join(shortcutDir, "health")
	outsideDir := filepath.Join(tmp, "outside")
	for _, d := range []string{repoA, shortcutSub, outsideDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	wsFile := filepath.Join(tmp, "workspaces.json")
	if err := os.WriteFile(wsFile, []byte(`[{"name":"personal","path":"`+shortcutDir+`"}]`), 0o600); err != nil {
		t.Fatalf("write workspaces.json: %v", err)
	}

	store, err := newSessionStore(filepath.Join(tmp, "data"), []string{rootDir})
	if err != nil {
		t.Fatalf("newSessionStore: %v", err)
	}
	store.setShortcuts(nil, wsFile)

	dirs, groups := store.discoverWorkspaces()
	if len(groups) < 2 {
		t.Fatalf("expected Shortcuts + repos groups, got %+v", groups)
	}
	if groups[0].Label != "Shortcuts" || len(groups[0].Items) != 1 {
		t.Fatalf("expected first group Shortcuts with 1 item, got %+v", groups[0])
	}
	if groups[0].Items[0].Name != "personal" {
		t.Fatalf("shortcut name = %q, want personal", groups[0].Items[0].Name)
	}
	// Subdirectory inside shortcut must NOT be expanded into picker items.
	for _, d := range dirs {
		if d == shortcutSub {
			t.Fatalf("shortcut subdir %s should not be expanded in discoverWorkspaces", d)
		}
	}
	// Shortcut directory (and subdirs) pass validateCwd; outside dirs fail.
	if _, err := store.validateCwd(shortcutDir); err != nil {
		t.Fatalf("validateCwd(shortcutDir) failed: %v", err)
	}
	if _, err := store.validateCwd(outsideDir); err == nil {
		t.Fatalf("validateCwd(outsideDir) unexpectedly succeeded")
	}

	// File viewer roots include the shortcut directory.
	srv := &server{sessions: store, disableDefaultAgentFileRoots: true}
	roots := srv.allowedFileRoots()
	found := false
	resolvedShortcut, _ := canonicalPath(shortcutDir)
	for _, r := range roots {
		if r == resolvedShortcut {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("allowedFileRoots() = %v, missing %s", roots, resolvedShortcut)
	}
}

func TestParseWorkspacesFlagValidation(t *testing.T) {
	list, err := parseWorkspacesFlag("personal=/tmp/a, work=/tmp/b")
	if err != nil || len(list) != 2 || list[0].Name != "personal" || list[1].Path != "/tmp/b" {
		t.Fatalf("unexpected parse result: %+v err=%v", list, err)
	}
	if _, err := parseWorkspacesFlag("invalid-entry"); err == nil {
		t.Fatalf("expected error for malformed entry")
	}
}
