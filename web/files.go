package main

import (
	"net/http"
	"os"
	"path/filepath"

	"mobailmux/web/aiview"
)

type filePreviewResponse = aiview.PreviewResponse

func (s *server) allowedFileRoots() []string {
	var raw []string
	if s.sessions != nil {
		raw = append(raw, s.sessions.roots()...)
		raw = append(raw, s.sessions.shortcutPaths()...)
		if fb := s.sessions.worktreeFallbackRoot(); fb != "" {
			if st, err := os.Stat(fb); err == nil && st.IsDir() {
				raw = append(raw, fb)
			}
		}
	}
	raw = append(raw, s.fileRoots...)
	// Automatically allow Antigravity artifact/scratch output directory for agy sessions.
	if s.agyBase != "" {
		raw = append(raw, filepath.Join(s.agyBase, "brain"))
	} else if !s.disableDefaultAgentFileRoots {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			brainDir := filepath.Join(home, ".gemini", "antigravity-cli", "brain")
			if st, err := os.Stat(brainDir); err == nil && st.IsDir() {
				raw = append(raw, brainDir)
			}
		}
	}
	return aiview.NormalizeRoots(raw)
}

func (s *server) blockedFilePaths() []string {
	var raw []string
	raw = append(raw, s.fileBlocked...)
	if s.sessions != nil && s.sessions.dataDir != "" {
		raw = append(raw, s.sessions.dataDir)
	}
	if s.uploads != nil && s.uploads.dir != "" {
		raw = append(raw, s.uploads.dir)
	}
	return aiview.NormalizeRoots(raw)
}

func (s *server) fileService() *aiview.Service {
	return aiview.New(aiview.Policy{
		Roots:   s.allowedFileRoots,
		Blocked: s.blockedFilePaths,
	})
}

func (s *server) handleFileRaw(w http.ResponseWriter, r *http.Request) {
	s.fileService().HandleRaw(w, r)
}

func (s *server) handleFileSandbox(w http.ResponseWriter, r *http.Request) {
	s.fileService().HandleSandbox(w, r)
}

func (s *server) handleFilePreview(w http.ResponseWriter, r *http.Request) {
	s.fileService().HandlePreview(w, r)
}
