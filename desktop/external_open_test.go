package main

import "testing"

func TestParseOpenURLMessage(t *testing.T) {
	valid := []struct {
		name string
		msg  string
		want string
	}{
		{
			name: "https preview URL",
			msg:  "mbx-app:open-url:https://host.example:8462/p/tok.sig/experiments/run-03/gallery.html",
			want: "https://host.example:8462/p/tok.sig/experiments/run-03/gallery.html",
		},
		{
			name: "loopback http URL with whitespace trimmed",
			msg:  "mbx-app:open-url:  http://127.0.0.1:7348/p/tok.sig/index.html  ",
			want: "http://127.0.0.1:7348/p/tok.sig/index.html",
		},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseOpenURLMessage(tc.msg, true)
			if !ok || got != tc.want {
				t.Fatalf("parseOpenURLMessage(%q, true) = (%q, %v), want (%q, true)", tc.msg, got, ok, tc.want)
			}
		})
	}

	rejected := []struct {
		name        string
		msg         string
		isMainFrame bool
	}{
		{"child iframe blocked", "mbx-app:open-url:https://host.example/p/tok/index.html", false},
		{"unknown prefix", "other:https://host.example/", true},
		{"empty URL", "mbx-app:open-url:", true},
		{"javascript scheme", "mbx-app:open-url:javascript:alert(1)", true},
		{"file scheme", "mbx-app:open-url:file:///etc/passwd", true},
		{"data scheme", "mbx-app:open-url:data:text/html,hi", true},
		{"missing host", "mbx-app:open-url:https:///only-path", true},
		{"embedded credentials", "mbx-app:open-url:https://user:pass@host.example/", true},
		{"control character", "mbx-app:open-url:https://host.example/\nfoo", true},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := parseOpenURLMessage(tc.msg, tc.isMainFrame); ok {
				t.Fatalf("parseOpenURLMessage(%q, %v) = (%q, true), want rejected", tc.msg, tc.isMainFrame, got)
			}
		})
	}
}
