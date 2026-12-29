# Agents

An agent in one slot can see the other slots, and an agent can run in an account of its own.

## Saved Web chats

Use `mbx history --search "usage"` to find local Web chats by title.
Copy the ID from the first column into `mbx history --id ID -n 5` to read
the last five messages. Both commands default to 20 results and accept
`--format json`. They need jq and read the local Web index and message
text without starting a terminal or resuming a chat. Tool details and
attachments are omitted. Set `MBX_WEB_DATA_DIR` if Web uses a custom data
directory. Only read chats the user has asked you to inspect.

## Agents in an account of their own


An agent can run as another account than yours, so it never reads your home,
keys or logins. Make the account and share your folders with it first (for
example with a dedicated account and bind mounts of your checkouts under
`/srv/agents`), then:

```bash
mbx config agent-user agent
cd ~/projects/site
mbx agent claude          # or: mbx agent codex, mbx agent agy, mbx agent grok, with flags
```

`mbx agent` runs the program as that account (`sudo -u agent -H`, which
resets the environment and logs the call), in the same folder as the account
sees it under `agent-root`: a bind mount of your folder is the same folder
(`test -ef`), so `~/projects/site` becomes `/srv/agents/projects/site`
without a list of paths. A folder it does not reach is refused. The terminal,
its tmux server and its shell stay yours; the account has its own home, logins
and tmux server. With `agent-user` at `none`, `mbx agent claude` just runs
`claude`.

`mbx who`, `mbx log` and the snapshot read such an agent's sessions from that
account's home (read access to its `.claude`, `.codex`, `.grok`, and
`.gemini/antigravity-cli` session folders is required), and a restore types
`mbx agent claude --resume <id>`, so it comes back as the same account.

## For AI Agents

An agent in one slot can see the others, and so can you. These commands
only read; `who` and `log` need `jq`.

```text
$ mbx who
SLOT  STATE  PROGRAM  NAME     FOLDER           DOING
a     busy   claude   api-a5   ~/projects/api   Rate limits for the API
b     idle   claude   site-8e  ~/projects/site  Login page fix
c*    busy   codex    -        ~/projects/docs  Agent guide
d     done   bash     -        ~                -
```

- `mbx who [slot] [--format json]` lists every running slot. `*` marks the
  slot it runs from. STATE is Claude Code's own status (`busy`, `idle`,
  ...) when the slot runs Claude Code. Otherwise it is the `mbx check`
  signal in lower case (`working`, `quiet`, `done`, `exited`). NAME is the
  Claude Code session name. DOING is the session's own title (Claude Code's
  title, the Codex thread name, Antigravity's title from
  `conversation_summaries.db`, or Grok Build's `summary.json`, falling back
  to its first prompt), or else its last prompt. JSON adds the session id,
  transcript path, full last prompt, pid, and `attached`.
- `mbx log <slot> [-n N] [--format json]` shows the last N entries (default
  20) of the conversation, read from the agent's own transcript: Claude
  Code's `~/.claude/projects/*/<session>.jsonl`, Codex's rollout file,
  Antigravity's `~/.gemini/antigravity-cli/brain/<session>/.system_generated/logs/transcript.jsonl`,
  or Grok Build's `~/.grok/sessions/<session>/events.jsonl`.
  It shows prompts, messages from other sessions, replies, and tool calls
  (first line in text, in full in JSON). It reads from the end of the file,
  so transcripts of hundreds of megabytes stay fast.
- `mbx peek <slot> [-n N] [--format json]` prints the screen as plain text
  (`tmux capture-pane`), for any program. With `-n N` it prints the last N
  lines including scrollback.
- `mbx consult [--agents agy,codex,grok] [--resume ID] [--mode read-only|edit] [--cwd DIR] [--format json] [--dry-run] <prompt>`
  invokes one or more unmodified local agent CLIs (`agy`, `codex`, `grok`) in
  parallel or continues an existing peer session with `--resume`. Defaults to
  `--mode read-only`, enforces a recursion limit via `MBX_CONSULT_DEPTH`, and
  uses each CLI's existing local login.

Claude Code sessions already message each other with Claude Code's own
`SendMessage` tool. The address is the NAME that `mbx who` shows, which is
the same name `ListAgents` lists. Mobailmux adds no second channel, and it
never types into a slot to pass a message on.

`skills/mobailmux/SKILL.md` teaches an agent all of this. Link it into your
agents' skill folders (for example `~/.claude/skills/mobailmux`). After that,
"use mobailmux to see what my other sessions are doing" works in any session.

Measured on 2026-11-03, on a 4-core Linux machine at load average 12 with
seven Claude Code slots: `mbx who` took 1.3 to 1.6 s (1.4 s of CPU, 5 MB of
memory), and `mbx log` on a 59 MB transcript took 0.7 to 0.8 s. Nothing runs
in the background for these commands.

