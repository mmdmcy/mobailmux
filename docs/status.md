# Status and activity

The status and check commands read tmux only. They never read the terminal text.

## The status command


`mbx status` works inside or outside tmux:

```text
SLOT  STATE    ATTACHED  COMMAND        DIRECTORY
a     IDLE     no        bash           /terminal-home
b     ACTIVE   no        pi             /projects/site
c     EMPTY    -         -              -
```

- `IDLE`: the terminal is at a shell prompt and ready for another command.
- `ACTIVE`: a foreground command currently owns the terminal.
- `EXITED`: tmux is retaining a pane whose command exited.
- `EMPTY`: the slot does not exist.

This is deliberately tmux-level status. An interactive AI harness remains
`ACTIVE` while it is open, even when it is waiting at its own prompt; Mobailmux
does not install hooks or inspect its output to guess whether an agent turn is
finished.

## Activity check

`mbx check` adds a deliberately conservative heuristic based on tmux's native
last-activity timestamp:

```text
SLOT  SIGNAL   SILENT    COMMAND        DIRECTORY
a     DONE     -         bash           /terminal-home
b     WORKING  4s        pi             /projects/site
c     QUIET    83s       codex          /projects/app
```

- `DONE`: the foreground command ended and the shell is back.
- `WORKING`: the terminal produced activity within the last 5 seconds.
- `QUIET`: a foreground command is still open, but its terminal has been silent
  for at least 5 seconds.

`QUIET` is a useful "probably done or waiting" signal, not proof. An agent can
be silently thinking, waiting on a network request, or running a command that
does not print output. Conversely, an idle TUI may occasionally redraw itself.
The command never reads the terminal text; it only reads tmux's activity time.
Full-screen TUI redraws count as activity, including counters such as Codex's
`Thinking... 17s`, even when they repeatedly overwrite the same line.

`mbx config quiet 120` changes the default 5-second threshold; for one run:

```bash
MBX_QUIET_SECONDS=120 mbx check
```

