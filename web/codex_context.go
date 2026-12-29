package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

var codexThreadID = regexp.MustCompile("^[0-9a-fA-F-]{36}$")

// turn.completed reports cumulative usage. Match it to the rollout's last
// model call. Missing or stale telemetry must never produce a context warning.
func attachCodexContext(id string, u *Usage) {
	if u == nil || u.ContextTokens > 0 || !codexThreadID.MatchString(id) || u.InputTokens <= 0 {
		return
	}
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		dir, err := os.UserHomeDir()
		if err != nil {
			return
		}
		home = filepath.Join(dir, ".codex")
	}
	paths, err := filepath.Glob(filepath.Join(home, "sessions", "????", "??", "??", "rollout-*-"+id+".jsonl"))
	if err != nil || len(paths) != 1 {
		return
	}
	f, err := os.Open(paths[0])
	if err != nil {
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return
	}
	const limit = 1 << 20
	tail, err := io.ReadAll(io.NewSectionReader(f, max(0, st.Size()-limit), limit))
	if err != nil {
		return
	}
	for len(tail) > 0 {
		i := bytes.LastIndexByte(tail, '\n')
		line := tail[i+1:]
		tail = tail[:max(0, i)]
		if !bytes.Contains(line, []byte(`"token_count"`)) {
			continue
		}
		var event struct {
			Type    string
			Payload struct {
				Type string
				Info struct {
					Total Usage `json:"total_token_usage"`
					Last  Usage `json:"last_token_usage"`
				}
			}
		}
		if json.Unmarshal(line, &event) != nil || event.Type != "event_msg" || event.Payload.Type != "token_count" {
			continue
		}
		info := event.Payload.Info
		if info.Total.InputTokens == u.InputTokens && info.Total.OutputTokens == u.OutputTokens && info.Last.TotalTokens > 0 {
			u.ContextTokens = info.Last.TotalTokens
			return
		}
	}
}
