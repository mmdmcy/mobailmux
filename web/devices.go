package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// DeviceLink represents an optional peer mbx-web instance shown in the UI device switcher.
type DeviceLink struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Current bool   `json:"current,omitempty"`
}

func defaultHostName() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	h = strings.TrimSpace(h)
	if idx := strings.IndexByte(h, '.'); idx > 0 {
		h = h[:idx]
	}
	if len(h) > 64 {
		h = h[:64]
	}
	return h
}

func validateDeviceEntry(name, rawURL string) (DeviceLink, error) {
	name = strings.TrimSpace(name)
	rawURL = strings.TrimSpace(rawURL)
	if name == "" || len(name) > 64 {
		return DeviceLink{}, fmt.Errorf("invalid device name %q", name)
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return DeviceLink{}, fmt.Errorf("invalid device URL %q for %q", rawURL, name)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return DeviceLink{}, fmt.Errorf("device URL %q must use http or https", rawURL)
	}
	if u.User != nil || u.Fragment != "" {
		return DeviceLink{}, fmt.Errorf("device URL %q contains forbidden parts", rawURL)
	}
	return DeviceLink{Name: name, URL: rawURL}, nil
}

// parseDevicesFlag parses a comma-separated list of "name=url" entries.
func parseDevicesFlag(raw string) ([]DeviceLink, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var out []DeviceLink
	seen := make(map[string]bool)
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		name, addr, ok := strings.Cut(item, "=")
		if !ok {
			return nil, fmt.Errorf("device entry %q must be formatted as name=url", item)
		}
		entry, err := validateDeviceEntry(name, addr)
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(entry.Name)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, entry)
	}
	return out, nil
}

// loadDevicesFile loads a JSON array of {"name": "...", "url": "..."} entries.
// A missing file is treated as empty so external integrations can populate it later.
func loadDevicesFile(path string) ([]DeviceLink, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var parsed []struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("parse devices file %s: %w", path, err)
	}
	var out []DeviceLink
	seen := make(map[string]bool)
	for _, p := range parsed {
		entry, err := validateDeviceEntry(p.Name, p.URL)
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(entry.Name)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, entry)
	}
	return out, nil
}

func (s *server) resolveDevices() []DeviceLink {
	var list []DeviceLink
	if s.devicesFile != "" {
		if fromFile, err := loadDevicesFile(s.devicesFile); err == nil && len(fromFile) > 0 {
			list = append(list, fromFile...)
		}
	}
	if len(s.staticDevices) > 0 {
		seen := make(map[string]bool, len(list))
		for _, d := range list {
			seen[strings.ToLower(d.Name)] = true
		}
		for _, d := range s.staticDevices {
			if !seen[strings.ToLower(d.Name)] {
				list = append(list, d)
			}
		}
	}
	if len(list) == 0 {
		return nil
	}
	out := make([]DeviceLink, len(list))
	for i, d := range list {
		d.Current = s.hostName != "" && strings.EqualFold(d.Name, s.hostName)
		out[i] = d
	}
	return out
}
