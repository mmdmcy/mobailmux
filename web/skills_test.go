package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func TestParseSkillFrontmatter(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		wantName string
		wantDesc string
		wantOff  bool
	}{
		{
			name:     "single line",
			raw:      "---\nname: lean-engineering\ndescription: Keep things simple.\n---\n# Body\n",
			wantName: "lean-engineering",
			wantDesc: "Keep things simple.",
		},
		{
			name:     "folded block and disabled slash",
			raw:      "---\nname: \"internal-tool\"\ndescription: >-\n  First line of description\n  and second line.\ndisable-slash-command: true\n---\nBody\n",
			wantName: "internal-tool",
			wantDesc: "First line of description and second line.",
			wantOff:  true,
		},
		{
			name:     "no frontmatter",
			raw:      "# Plain markdown skill\n",
			wantName: "",
			wantDesc: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotName, gotDesc, gotOff := parseSkillFrontmatter(tc.raw)
			if gotName != tc.wantName || gotDesc != tc.wantDesc || gotOff != tc.wantOff {
				t.Fatalf("got (%q, %q, %v), want (%q, %q, %v)", gotName, gotDesc, gotOff, tc.wantName, tc.wantDesc, tc.wantOff)
			}
		})
	}
}

func TestSkillsEndpointDiscoveryAndValidation(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	agy := writeScript(t, tmp, "mock-agy", `[ "$1" = models ] && exit 0`)
	codex := writeScript(t, tmp, "mock-codex", mockCatalog)
	srv, ts, token, root, _ := newTestServer(t, agy, codex)
	srv.skillsHome = tmp
	srv.grokHome = filepath.Join(tmp, ".grok")

	repo := filepath.Join(root, "repo")
	subDir := filepath.Join(repo, "sub")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}

	writeSkill := func(base, folder, content string) {
		t.Helper()
		dir := filepath.Join(base, folder)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Workspace skill overrides global skill with same name.
	writeSkill(filepath.Join(repo, ".agents", "skills"), "shared-skill", "---\nname: shared-skill\ndescription: Workspace override.\n---\n")
	writeSkill(filepath.Join(tmp, ".gemini", "config", "skills"), "shared-skill", "---\nname: shared-skill\ndescription: Global fallback.\n---\n")
	writeSkill(filepath.Join(tmp, ".gemini", "config", "skills"), "agy-only", "---\nname: agy-only\ndescription: Agy global skill.\n---\n")
	writeSkill(filepath.Join(tmp, ".codex", "skills"), "codex-only", "---\nname: codex-only\ndescription: Codex global skill.\n---\n")
	writeSkill(filepath.Join(tmp, ".codex", "skills"), ".system", "---\nname: hidden-sys\ndescription: Hidden.\n---\n")
	writeSkill(filepath.Join(tmp, ".grok", "skills"), "grok-user", "---\nname: grok-user\ndescription: Grok user skill.\n---\n")
	writeSkill(filepath.Join(tmp, ".grok", "bundled", "skills"), "grok-bundled", "---\nname: grok-bundled\ndescription: Grok bundled skill.\n---\n")
	writeSkill(filepath.Join(tmp, ".grok", "bundled", "skills"), "shared", "---\nname: shared\ndescription: Internal helper.\n---\n")

	getSkills := func(rawQuery string) (*http.Response, SkillsResponse) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/skills?"+rawQuery, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /api/skills?%s: %v", rawQuery, err)
		}
		var out SkillsResponse
		if resp.StatusCode == http.StatusOK {
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatalf("decode skills: %v", err)
			}
		}
		_ = resp.Body.Close()
		return resp, out
	}

	// Unauth must fail closed.
	unauth, err := http.Get(ts.URL + "/api/skills?harness=agy")
	if err != nil {
		t.Fatal(err)
	}
	_ = unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauth.StatusCode)
	}

	// Bad harness -> 400.
	badH, _ := getSkills("harness=unknown")
	if badH.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad harness status = %d, want 400", badH.StatusCode)
	}

	// Disallowed cwd outside roots -> 400.
	badCwd, _ := getSkills("harness=agy&cwd=" + url.QueryEscape(tmp))
	if badCwd.StatusCode != http.StatusBadRequest {
		t.Fatalf("disallowed cwd status = %d, want 400", badCwd.StatusCode)
	}

	// Agy from subdir discovers ancestor .agents/skills and overrides global.
	respAgy, agyOut := getSkills("harness=agy&cwd=" + url.QueryEscape(subDir))
	if respAgy.StatusCode != http.StatusOK || agyOut.SkillPrefix != "/" {
		t.Fatalf("unexpected agy response: code=%d prefix=%q", respAgy.StatusCode, agyOut.SkillPrefix)
	}
	if len(agyOut.Skills) != 2 || agyOut.Skills[0].Name != "shared-skill" || agyOut.Skills[0].Scope != "workspace" || agyOut.Skills[0].Description != "Workspace override." {
		t.Fatalf("unexpected agy skills: %+v", agyOut.Skills)
	}

	// Codex uses $ prefix and ignores .system.
	respCodex, codexOut := getSkills("harness=codex&cwd=" + url.QueryEscape(repo))
	if respCodex.StatusCode != http.StatusOK || codexOut.SkillPrefix != "$" {
		t.Fatalf("unexpected codex response: code=%d prefix=%q", respCodex.StatusCode, codexOut.SkillPrefix)
	}
	if len(codexOut.Skills) != 2 || codexOut.Skills[0].Name != "shared-skill" || codexOut.Skills[1].Name != "codex-only" {
		t.Fatalf("unexpected codex skills: %+v", codexOut.Skills)
	}

	// Grok uses / prefix, reads user + bundled, skips bundled "shared".
	respGrok, grokOut := getSkills("harness=grok")
	if respGrok.StatusCode != http.StatusOK || grokOut.SkillPrefix != "/" {
		t.Fatalf("unexpected grok response: code=%d prefix=%q", respGrok.StatusCode, grokOut.SkillPrefix)
	}
	if len(grokOut.Skills) != 2 || grokOut.Skills[0].Name != "grok-user" || grokOut.Skills[1].Name != "grok-bundled" || grokOut.Skills[1].Scope != "bundled" {
		t.Fatalf("unexpected grok skills: %+v", grokOut.Skills)
	}
}
