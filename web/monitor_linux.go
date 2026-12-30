package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type turnSample struct {
	at      time.Time
	source  string
	cpuUsec int64
	readers map[string]time.Time
}

func sampleTurn(pid int, scope string, prev *turnSample) (*turnSample, *TurnResources) {
	return sampleLinuxTurn("/proc", "/sys/fs/cgroup", pid, scope, prev, time.Now())
}

// Only charge a cgroup if this process has entered its own named scope.
// During launch the agent can still be in the web server's shared group.
func readTurnScope(procDir, root, scope string) (string, int64, int64, []string) {
	if scope == "" || filepath.Base(scope) != scope || !strings.HasSuffix(scope, ".scope") {
		return "", 0, 0, nil
	}
	raw, _ := os.ReadFile(filepath.Join(procDir, "cgroup"))
	for _, line := range strings.Split(string(raw), "\n") {
		name, ok := strings.CutPrefix(line, "0::/")
		if !ok || !filepath.IsLocal(name) || filepath.Base(name) != scope {
			continue
		}
		dir := filepath.Join(root, name)
		mem, _ := os.ReadFile(filepath.Join(dir, "memory.current"))
		bytes, err := strconv.ParseInt(strings.TrimSpace(string(mem)), 10, 64)
		pids, _ := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
		cpu, _ := os.ReadFile(filepath.Join(dir, "cpu.stat"))
		if err != nil || len(pids) == 0 {
			break
		}
		for _, row := range strings.Split(string(cpu), "\n") {
			if val, ok := strings.CutPrefix(row, "usage_usec "); ok {
				if usec, err := strconv.ParseInt(val, 10, 64); err == nil {
					return dir, usec, bytes, strings.Fields(string(pids))
				}
			}
		}
	}
	return "", 0, 0, nil
}

func isTerminalWaitSite(site string) bool {
	switch site {
	case "n_tty_read", "tty_read", "wait_woken", "poll_schedule_timeout", "do_poll":
		return true
	default:
		return false
	}
}

// A tty file descriptor alone is not evidence of a wait. Prefer the actual
// read descriptor. When the kernel hides syscall details or a program polls
// multiple descriptors, require an explicit /dev/tty and a matching wait site.
// Check wchan first because it does not trigger Yama ptrace-attach checks on
// unrelated threads in the scope. Never open the terminal itself or retain
// syscall arguments.
func terminalReader(task string) bool {
	wait, waitErr := os.ReadFile(filepath.Join(task, "wchan"))
	var waitSite string
	if waitErr == nil {
		waitSite, _, _ = strings.Cut(strings.TrimSpace(string(wait)), ".")
		if waitSite != "" && !isTerminalWaitSite(waitSite) {
			return false
		}
	}
	raw, _ := os.ReadFile(filepath.Join(task, "syscall"))
	fields := strings.Fields(string(raw))
	if len(fields) >= 2 {
		call, err := strconv.Atoi(fields[0])
		if err == nil && (call == syscall.SYS_READ || call == syscall.SYS_READV) {
			fd, err := strconv.ParseUint(fields[1], 0, 32)
			if err != nil {
				return false
			}
			dest, _ := os.Readlink(filepath.Join(task, "fd", strconv.FormatUint(fd, 10)))
			if dest == "/dev/tty" {
				return true
			}
			number, ok := strings.CutPrefix(dest, "/dev/pts/")
			_, err = strconv.ParseUint(number, 10, 32)
			return ok && err == nil
		}
	}
	if waitErr != nil || !isTerminalWaitSite(waitSite) {
		return false
	}
	dir, err := os.Open(filepath.Join(task, "fd"))
	if err != nil {
		return false
	}
	defer dir.Close()
	fds, _ := dir.Readdirnames(32)
	for _, fd := range fds {
		if dest, _ := os.Readlink(filepath.Join(task, "fd", fd)); dest == "/dev/tty" {
			return true
		}
	}
	return false
}

func sampleLinuxTurn(proc, root string, pid int, scope string, prev *turnSample, now time.Time) (*turnSample, *TurnResources) {
	if pid <= 0 {
		return nil, nil
	}
	id := strconv.Itoa(pid)
	source, cpu, memory, pids := readTurnScope(filepath.Join(proc, id), root, scope)
	if source == "" {
		pids = []string{id}
	}
	s := &turnSample{at: now, source: source, cpuUsec: cpu, readers: make(map[string]time.Time)}
	res := &TurnResources{MemoryBytes: memory, Isolated: source != ""}
	// Bound procfs work even if a command creates an excessive number of threads.
	const maxTasks = 2048
	remaining := maxTasks
	seen := make(map[string]bool)
	for len(pids) > 0 && len(seen) < maxTasks {
		p := pids[0]
		pids = pids[1:]
		if seen[p] {
			continue
		}
		seen[p] = true
		dir := filepath.Join(proc, p)
		stat, _ := os.ReadFile(filepath.Join(dir, "stat"))
		// The command name may contain spaces and parentheses.
		line := string(stat)
		fields := strings.Fields(line[strings.LastIndexByte(line, ')')+1:])
		if len(fields) < 22 || fields[0] == "Z" {
			continue
		}
		res.Processes++
		if source == "" {
			// Linux procfs on supported platforms exports USER_HZ=100.
			// Include reaped children so CPU stays cumulative across short builds.
			for _, value := range fields[11:15] {
				ticks, _ := strconv.ParseInt(value, 10, 64)
				s.cpuUsec += ticks * 10000
			}
			rss, _ := strconv.ParseInt(fields[21], 10, 64)
			res.MemoryBytes += rss * int64(os.Getpagesize())
		}
		if remaining <= 0 {
			continue
		}
		tasks, err := os.Open(filepath.Join(dir, "task"))
		if err != nil {
			continue
		}
		tids, _ := tasks.Readdirnames(remaining)
		tasks.Close()
		remaining -= len(tids)
		for _, tid := range tids {
			task := filepath.Join(dir, "task", tid)
			if source == "" && len(pids) < maxTasks {
				children, _ := os.ReadFile(filepath.Join(task, "children"))
				pids = append(pids, strings.Fields(string(children))...)
			}
			if !terminalReader(task) {
				continue
			}
			key := p + "/" + fields[19] + "/" + tid
			since := now
			if prev != nil && !prev.readers[key].IsZero() {
				since = prev.readers[key]
			}
			s.readers[key] = since
			if now.Sub(since) >= 15*time.Second {
				res.InputWait = true
			}
		}
	}
	if res.Processes == 0 {
		return nil, nil
	}
	if prev != nil && source == prev.source && now.After(prev.at) && s.cpuUsec >= prev.cpuUsec {
		percent := float64(s.cpuUsec-prev.cpuUsec) / 10000 / now.Sub(prev.at).Seconds()
		res.CPUPercent = &percent
	}
	return s, res
}
