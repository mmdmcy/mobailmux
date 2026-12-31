# Usage

Contents: [Commands](#commands) · [Sidebar UI](#sidebar-ui) · [Surviving a reboot](#surviving-a-reboot)

This page lists every command and the sidebar. Settings are in [settings.md](settings.md); status and activity in [status.md](status.md); agents in [agents.md](agents.md).

## Commands


```bash
mbx ui         # sidebar of all terminals; tap one to switch
mbx r a        # create terminal a, or return to it
mbx r b        # create terminal b, or return to it
mbx check      # estimate which commands are working or quiet
mbx check b    # check terminal b
mbx status     # inspect all ten terminals from outside tmux
mbx status b   # inspect terminal b
mbx detach     # leave this terminal or mbx ui (slots keep running)
mbx stop a     # stop terminal a
mbx stop all   # stop every Mobailmux terminal
mbx save       # save now (it also saves every 30s in the background)
mbx restore    # bring them back after a reboot (mbx ui does this itself)
mbx who        # which agent runs in each terminal, and what it works on
mbx log b      # the recent conversation of the agent in terminal b
mbx peek b     # what terminal b shows right now, as text
mbx history    # search or read saved local mbx-web chats (needs jq)
mbx consult    # run read-only or resumed peer reviews via agy, codex, or grok
mbx agent CMD  # run an agent in its configured account (see docs/agents.md)
mbx config     # show the settings; mbx config layout top changes one
mbx install-app https://host:8462/  # desktop shortcut (.app on macOS, .desktop on Linux)
```

A new slot starts as an untouched shell in your home directory. From there,
`cd` wherever you want and run whatever you want. Mobailmux does not type a
command, launch a harness, clear the screen, change an existing slot's working
directory, or restart a process.

To close a terminal, quit what runs in it and type `exit` at its shell, or use
`mbx stop a`. Detach without stopping your work with `mbx detach`, `Ctrl-b d`,
or `× detach` (`×` on the tab row) in `mbx ui`. Running `mbx r a` later
returns to exactly the terminal you left.

Mouse support is enabled for each Mobailmux slot, including existing slots when
you resume them. Use the mouse wheel or a touchpad to scroll through tmux
history; start typing to exit scrollback and send the key straight to your
prompt, or press `Esc` to leave scrollback without typing. Selecting a slot in
`mbx ui` (including re-tapping the currently open slot) or resuming with
`mbx r <slot>` also exits scrollback (`copy-mode`) automatically.

In the sidebar layout of `mbx ui`, click `↑ scroll` to open a read-only
scrollback split above the live slot. Mouse-wheel scrolling inside that top
pane does not move keyboard focus, so you can read earlier output while typing
into the live prompt below. Click `× scroll` (or switch slots) to close it.
Because the split lives inside your own UI session, other devices viewing the
same slot are unaffected.

Mobailmux sets tmux's `escape-time` to `10` ms (so `Esc` in nested `mbx ui`
sessions exits quickly instead of waiting for two 500 ms delays) and raises
`history-limit` to at least `10000` lines.

Note that in a single tmux pane, scrolling back replaces the live bottom view
with history; use `↑ scroll` in `mbx ui` when you want both visible at once.
Non-ASCII keys typed while in `copy-mode` are not individually rebound, so
press `Esc` first (or use `↑ scroll`) when composing non-ASCII text.

## Sidebar UI


`mbx ui` shows every running slot in a narrow sidebar, with the selected slot
beside it, all inside your current terminal. It needs nothing beyond tmux, so it
works the same over SSH from a phone as on the desktop.

```text
 MOBAILMUX      │alice@laptop ~/projects/site %
                │
 a ○ zsh        │
   ~            │
 b ● pi         │
   site         │
                │
 + new          │
                │
 ↑ scroll       │
 × detach       │
```

On a window narrower than 80 columns, such as a phone in portrait over SSH,
the sidebar becomes one row of tabs above the slot, so the slot keeps the full
width. Each tab shows the slot, its signal, and its folder; folder names
shrink evenly until every tab fits.

```text
 a○ ~  b● site  c● api  +  ×
────────────────────────────
alice@laptop ~/projects/site %
```

Turning the phone sideways switches to the sidebar and back. To keep one
layout, run `mbx config layout side` or `mbx config layout top`; to show the
program instead of the folder, `mbx config tab-label program` (see
[settings.md](settings.md)).

- Tap or click a slot to show it. `+ new` (or `+` on the tab row) creates the
  next empty slot.
- `○` shell prompt, `●` yellow working, `●` green quiet, `✕` exited — the same
  signals as `mbx check`.
- Keys, `Ctrl-b`, scrolling, and `mbx r <slot>` all work normally inside the
  shown slot.
- `× detach` (or `×` on the tab row), `mbx detach`, or `Ctrl-b d` closes the UI.
  Your slots keep running.
- To close a slot for good, quit what runs in it (for example `/exit` in
  Claude Code, Codex, Antigravity, or Grok Build), then type `exit` at the shell. The UI moves on to
  another slot, or exits cleanly back to your shell when it was the last one, and the slot will not come back after a reboot.

Copying works with the mouse: highlight text and it lands in the system
clipboard (`pbcopy` on macOS, `wl-copy` or `xclip` on Linux), and so do copies
made by apps inside a slot, such as Claude Code's. mbx sets tmux's
`copy-command` and a `pane-set-clipboard` hook for this, because Apple's
Terminal ignores the OSC 52 copy sequence those apps send. With no clipboard
tool on the device (for example over SSH), copies are passed outward as OSC 52
for terminals that support it.

The UI is a throwaway tmux session that only views your slots, so each device
can open its own. `mbx config width 20` changes the sidebar width (default 16).

## Surviving a reboot


tmux sessions cannot survive a shutdown, so Mobailmux remembers them instead.
A small background job inside the tmux server saves a snapshot every 30
seconds while any slot exists, whether or not you are attached; `mbx save`
saves immediately. The job starts with `mbx r`, `mbx ui`, `mbx save`, or
`mbx restore`, and ends with the tmux server. `mbx config save 60` changes
the interval. After a reboot, the first `mbx ui` (or `mbx restore`) recreates every
saved slot in its directory and types the command that resumes its agent:

- Claude Code: `claude --resume <session id>`, read from the running CLI's
  `~/.claude/sessions/<pid>.json`.
- Codex: `codex resume <thread id>` in the thread's own directory when the
  command line identifies the thread; otherwise the `codex resume` picker.
- Antigravity (`agy`): `agy --resume <session id>`, read from the running
  process's open `~/.gemini/antigravity-cli/presence/<session id>.lock`
  descriptor (or `agy` when no session ID is present). Preserved flags:
  `--dangerously-skip-permissions`, `--yolo`, `--sandbox`, and `--model`.
- Grok Build (`grok`): `grok --resume <session id>`, read from the running
  process's open `~/.grok/sessions/<session id>/` descriptor or arguments
  (preserving `--model`, `--effort`/`--reasoning-effort`, `--always-approve`,
  and `--permission-mode`).
- Anything else: a plain shell in the same directory.

If the saved directory is unavailable, Mobailmux skips the agent. A plain
shell without a saved command can still open in your home directory.

Put the Codex profile, sandbox and approval flags before the prompt or
subcommand so the snapshot can preserve them. An explicit sandbox bypass
also carries over. Mobailmux stops collecting flags at the first unrecognized
argument. It does not replay the prompt. The snapshot is a plain
tab-separated file at `~/.local/state/mobailmux/slots.tsv` that you can edit.
`mbx stop` removes stopped slots from it, so they do not come back.
