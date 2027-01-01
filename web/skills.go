package main

import (
	"bufio"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	maxSkillHeaderBytes = 16 * 1024
	maxSkillDescLen     = 280
)

// SkillInfo describes one discovered agent skill from a SKILL.md manifest.
type SkillInfo struct {
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
	Scope         string `json:"scope"` // "workspace", "global", or "bundled"
	SlashDisabled bool   `json:"slash_disabled,omitempty"`
}

// SkillsResponse is returned by GET /api/skills.
type SkillsResponse struct {
	Harness     string      `json:"harness"`
	SkillPrefix string      `json:"skill_prefix"` // "$" for codex, "/" for agy and grok
	Skills      []SkillInfo `json:"skills"`
}

func skillPrefixForHarness(harness string) string {
	if harness == "codex" {
		return "$"
	}
	return "/"
}

func unquoteYAMLValue(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 {
		if (v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'') {
			return strings.TrimSpace(v[1 : len(v)-1])
		}
	}
	return v
}

func truncateSkillDesc(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxSkillDescLen {
		return s
	}
	cut := strings.LastIndexByte(s[:maxSkillDescLen-1], ' ')
	if cut < maxSkillDescLen/2 {
		cut = maxSkillDescLen - 1
	}
	return strings.TrimRight(s[:cut], ".,;: ") + "…"
}

// parseSkillFrontmatter extracts name, description, and disable-slash-command
// from the YAML frontmatter of a SKILL.md file using zero external dependencies.
func parseSkillFrontmatter(raw string) (name, desc string, slashDisabled bool) {
	sc := bufio.NewScanner(strings.NewReader(raw))
	if !sc.Scan() || strings.TrimSpace(sc.Text()) != "---" {
		return "", "", false
	}

	var blockKey string
	var blockLines []string
	flushBlock := func() {
		if blockKey == "description" && len(blockLines) > 0 {
			desc = strings.Join(blockLines, " ")
		}
		blockKey = ""
		blockLines = nil
	}

	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" || trimmed == "..." {
			flushBlock()
			break
		}
		if blockKey != "" {
			if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
				if trimmed != "" {
					blockLines = append(blockLines, trimmed)
				}
				continue
			}
			if trimmed == "" {
				continue
			}
			flushBlock()
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		val = strings.TrimSpace(val)
		switch key {
		case "name":
			name = unquoteYAMLValue(val)
		case "description":
			if val == ">" || val == ">-" || val == ">+" || val == "|" || val == "|-" || val == "|+" {
				blockKey = "description"
				blockLines = nil
			} else {
				desc = unquoteYAMLValue(val)
			}
		case "disable-slash-command", "disable_slash_command":
			slashDisabled = strings.EqualFold(unquoteYAMLValue(val), "true")
		}
	}
	flushBlock()
	return strings.TrimSpace(name), truncateSkillDesc(desc), slashDisabled
}

func readSkillDir(dir, scope string, seen map[string]bool, out *[]SkillInfo) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		entryName := entry.Name()
		if entryName == "" || strings.HasPrefix(entryName, ".") {
			continue
		}
		if scope == "bundled" && entryName == "shared" {
			continue
		}
		fullDir := filepath.Join(dir, entryName)
		info, err := os.Stat(fullDir) // follows symlinks
		if err != nil || !info.IsDir() {
			continue
		}
		skillFile := filepath.Join(fullDir, "SKILL.md")
		f, err := os.Open(skillFile)
		if err != nil {
			continue
		}
		buf, readErr := io.ReadAll(io.LimitReader(f, maxSkillHeaderBytes))
		_ = f.Close()
		if readErr != nil {
			continue
		}
		name, desc, slashDisabled := parseSkillFrontmatter(string(buf))
		if name == "" {
			name = entryName
		}
		key := strings.ToLower(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		*out = append(*out, SkillInfo{
			Name:          name,
			Description:   desc,
			Scope:         scope,
			SlashDisabled: slashDisabled,
		})
	}
}

func ancestorSkillDirs(cwd, home, subRel string) []string {
	if strings.TrimSpace(cwd) == "" {
		return nil
	}
	cur := filepath.Clean(cwd)
	homeClean := ""
	if strings.TrimSpace(home) != "" {
		homeClean = filepath.Clean(home)
	}
	var dirs []string
	for depth := 0; depth < 16; depth++ {
		dirs = append(dirs, filepath.Join(cur, subRel))
		// Stop once we reach a VCS repo root or the user's home directory.
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			break
		}
		if _, err := os.Stat(filepath.Join(cur, ".jj")); err == nil {
			break
		}
		if homeClean != "" && cur == homeClean {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return dirs
}

func (s *server) skillsHomeDir() string {
	if strings.TrimSpace(s.skillsHome) != "" {
		return strings.TrimSpace(s.skillsHome)
	}
	home, _ := os.UserHomeDir()
	return home
}

func (s *server) discoverSkills(harness, cwd string) []SkillInfo {
	home := s.skillsHomeDir()
	seen := make(map[string]bool)
	skills := make([]SkillInfo, 0, 24)

	type dirSpec struct {
		path  string
		scope string
	}
	var specs []dirSpec

	switch harness {
	case "agy":
		for _, d := range ancestorSkillDirs(cwd, home, filepath.Join(".agents", "skills")) {
			specs = append(specs, dirSpec{path: d, scope: "workspace"})
		}
		if home != "" {
			specs = append(specs,
				dirSpec{path: filepath.Join(home, ".gemini", "config", "skills"), scope: "global"},
				dirSpec{path: filepath.Join(home, ".agents", "skills"), scope: "global"},
				dirSpec{path: filepath.Join(home, ".gemini", "antigravity-cli", "skills"), scope: "global"},
				dirSpec{path: filepath.Join(home, ".gemini", "skills"), scope: "global"},
			)
		}
	case "codex":
		for _, d := range ancestorSkillDirs(cwd, home, filepath.Join(".agents", "skills")) {
			specs = append(specs, dirSpec{path: d, scope: "workspace"})
		}
		codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME"))
		if s.skillsHome != "" || codexHome == "" {
			if home != "" {
				codexHome = filepath.Join(home, ".codex")
			}
		}
		if codexHome != "" {
			specs = append(specs, dirSpec{path: filepath.Join(codexHome, "skills"), scope: "global"})
		}
		if home != "" {
			specs = append(specs, dirSpec{path: filepath.Join(home, ".agents", "skills"), scope: "global"})
		}
	case "grok":
		for _, d := range ancestorSkillDirs(cwd, home, filepath.Join(".grok", "skills")) {
			specs = append(specs, dirSpec{path: d, scope: "workspace"})
		}
		grokHome := s.grokHomeDir()
		if s.skillsHome != "" && s.grokHome == "" {
			grokHome = filepath.Join(home, ".grok")
		}
		if grokHome != "" {
			specs = append(specs, dirSpec{path: filepath.Join(grokHome, "skills"), scope: "global"})
		}
		if home != "" {
			specs = append(specs, dirSpec{path: filepath.Join(home, ".claude", "skills"), scope: "global"})
		}
		if grokHome != "" {
			specs = append(specs, dirSpec{path: filepath.Join(grokHome, "bundled", "skills"), scope: "bundled"})
		}
	}

	for _, spec := range specs {
		readSkillDir(spec.path, spec.scope, seen, &skills)
	}

	sort.Slice(skills, func(i, j int) bool {
		// Workspace skills first, then global, then bundled; alphabetical within each scope.
		rank := func(sc string) int {
			switch sc {
			case "workspace":
				return 0
			case "global":
				return 1
			default:
				return 2
			}
		}
		ri, rj := rank(skills[i].Scope), rank(skills[j].Scope)
		if ri != rj {
			return ri < rj
		}
		return strings.ToLower(skills[i].Name) < strings.ToLower(skills[j].Name)
	})
	return skills
}

func (s *server) handleSkills(w http.ResponseWriter, r *http.Request) {
	harness := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("harness")))
	if harness == "" {
		harness = "agy"
	}
	if harness != "agy" && harness != "codex" && harness != "grok" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "harness must be agy, codex, or grok"})
		return
	}
	cwd := strings.TrimSpace(r.URL.Query().Get("cwd"))
	if cwd != "" {
		validated, err := s.sessions.validateCwd(cwd)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		cwd = validated
	}

	writeJSON(w, http.StatusOK, SkillsResponse{
		Harness:     harness,
		SkillPrefix: skillPrefixForHarness(harness),
		Skills:      s.discoverSkills(harness, cwd),
	})
}
