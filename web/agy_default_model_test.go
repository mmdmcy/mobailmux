package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestMetaResolvesAgyDefaultModelFromSettings(t *testing.T) {
	tmp := t.TempDir()
	agyDir := filepath.Join(tmp, "agy-base")
	if err := os.MkdirAll(agyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mockAgy := writeScript(t, tmp, "mock-agy", `
if [ "$1" = "models" ]; then
  printf 'gemini-4-neon-high\tGemini Neon (High)\ngemini-helium-high\tGemini Helium (High)\n'
  exit 0
fi
exit 1
`)
	if err := os.WriteFile(filepath.Join(agyDir, "settings.json"), []byte(`{"model":"Gemini Neon (High)"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	srv, ts, tok, _, _ := newTestServer(t, mockAgy, filepath.Join(tmp, "missing-codex"))
	srv.grokBin = filepath.Join(tmp, "missing-grok")
	srv.agyBase = agyDir

	fetchAgy := func() *harnessInfo {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/meta", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status=%d", resp.StatusCode)
		}
		var payload struct {
			Harnesses []harnessInfo `json:"harnesses"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		for i := range payload.Harnesses {
			if payload.Harnesses[i].ID == "agy" {
				return &payload.Harnesses[i]
			}
		}
		t.Fatalf("agy harness missing from /api/meta: %+v", payload.Harnesses)
		return nil
	}

	agy := fetchAgy()
	if !agy.Available {
		t.Fatalf("expected available agy harness, got %+v", agy)
	}
	if agy.DefaultModel != "gemini-4-neon-high" {
		t.Fatalf("expected DefaultModel=gemini-4-neon-high, got %q", agy.DefaultModel)
	}
	if len(agy.Models) < 3 || agy.Models[0].ID != "" || agy.Models[0].Label != "Default (Gemini Neon (High))" {
		t.Fatalf("expected first model option to show resolved default, got %+v", agy.Models)
	}

	// Removing settings.json falls back cleanly to plain "Default" and empty DefaultModel.
	if err := os.Remove(filepath.Join(agyDir, "settings.json")); err != nil {
		t.Fatal(err)
	}
	agy2 := fetchAgy()
	if agy2.DefaultModel != "" || len(agy2.Models) < 1 || agy2.Models[0].Label != "Default" {
		t.Fatalf("expected plain Default fallback without settings.json, got %+v", agy2)
	}
}
