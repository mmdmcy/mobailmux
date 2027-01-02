# mbx-web

Contents: [Build and test](#build-and-test) · [Run](#run) · [Remote HTTPS with Tailscale Serve](#remote-https-with-tailscale-serve) · [Security notes](#security-notes)

`mbx-web` is a self-hosted, zero-dependency Go web and PWA chat interface for local AI coding agent CLIs (`agy`, `codex`, and `grok` / Grok Build), plus a `consult` CLI subcommand (`mbx consult`) for safe, read-only-by-default peer reviews and multi-turn communication between them. Static assets are embedded into a single binary with `//go:embed`.

## Build and test

Requires Go 1.24 or newer.

```bash
cd web
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o mbx-web .
node --check static/app.js
go vet ./...
go test -race ./...
```

### Shared vendored packages (`web/aiview` and `web/harness`)

`web/aiview` (safe local file/media preview endpoints and embedded `/aiview.js`) and `web/harness` (local CLI model discovery, flag builders, NDJSON parsers, and process-group turn runner) are vendored zero-dependency packages synced from the sibling `aiview` repository, tracked by `aiview.sha256` and `harness.sha256`. From the sibling `aiview` checkout (`cd ../aiview`), check drift (or omit `--check` to sync):

```bash
cd ../aiview
go run ./cmd/aiview-sync --part files --check --to ../mobailmux/web/aiview
go run ./cmd/aiview-sync --part harness --check --to ../mobailmux/web/harness
```

## Run

On first start, `mbx-web` binds to loopback (`127.0.0.1:7348`) and creates a random 32-byte access token (`0600`) if missing.

```bash
./mbx-web --init-token
./mbx-web --listen 127.0.0.1:7348
```

### Flags and environment variables

| Flag | Environment variable | Default |
|---|---|---|
| `--listen` | `MBX_WEB_LISTEN` | `127.0.0.1:7348` |
| `--token-file` | `MBX_WEB_TOKEN_FILE` | `~/.config/mobailmux/web.token` |
| `--data-dir` | `MBX_WEB_DATA_DIR` | `~/.local/share/mbx-web` |
| `--roots` | `MBX_WEB_ROOTS` | `~/Documents,~/Code,~` |
| `--workspaces` | `MBX_WEB_WORKSPACES` | Optional comma-separated `name=path` direct workspace shortcuts pinned in New chat |
| `--workspaces-file` | `MBX_WEB_WORKSPACES_FILE` | Optional JSON file of `[{"name","path"}]` workspace shortcuts (reads `workspaces.json` beside `--token-file` automatically when present) |
| `--file-roots` | `MBX_WEB_FILE_ROOTS` | Optional comma-separated extra read-only roots for the inline file/media viewer |
| `--agent-scopes` | `MBX_WEB_AGENT_SCOPES` | Enabled on Linux when the user has installed `mbxagents.slice` as described below |
| `--agy-bin` | `MBX_WEB_AGY_BIN` | `agy` |
| `--agy-skip-permissions` | `MBX_WEB_AGY_SKIP_PERMISSIONS` | `false` (pass `--dangerously-skip-permissions` to `agy`) |
| `--codex-bin` | `MBX_WEB_CODEX_BIN` | `codex` |
| `--grok-bin` | `MBX_WEB_GROK_BIN` | `grok` |
| `--grok-always-approve` | `MBX_WEB_GROK_ALWAYS_APPROVE` | `false` (pass `--always-approve` to headless `grok` turns) |
| `--host-name` | `MBX_WEB_HOST_NAME` | Short system hostname |
| `--devices` | `MBX_WEB_DEVICES` | Optional comma-separated `name=url` device switcher links |
| `--devices-file` | `MBX_WEB_DEVICES_FILE` | Optional JSON file of `[{"name","url"}]` device switcher links |
| `--oidc-issuer` | `MBX_WEB_OIDC_ISSUER` | Optional OpenID Connect issuer URL |
| `--oidc-client-id` | `MBX_WEB_OIDC_CLIENT_ID` | Optional OpenID Connect client ID |
| `--oidc-client-secret` / `--oidc-client-secret-file` | `MBX_WEB_OIDC_CLIENT_SECRET` / `MBX_WEB_OIDC_CLIENT_SECRET_FILE` | Optional OpenID Connect client secret (stripped from child CLIs) |
| `--oidc-redirect-url` | `MBX_WEB_OIDC_REDIRECT_URL` | Optional OpenID Connect callback URL (`/auth/oidc/callback`) |
| `--oidc-allowed-subjects` / `--oidc-allowed-emails` | `MBX_WEB_OIDC_ALLOWED_SUBJECTS` / `MBX_WEB_OIDC_ALLOWED_EMAILS` | Optional comma-separated OIDC identity allowlist |
| `--oidc-auto-login` | `MBX_WEB_OIDC_AUTO_LOGIN` | `true` when OIDC is enabled (`/?local=1` opens local token fallback) |
| `--init-token` | — | Create token file if missing and exit |

You can also pass a token directly with `MBX_WEB_TOKEN` (it is stripped from child CLI processes along with `MBX_WEB_OIDC_CLIENT_SECRET`).

### Optional device switcher and OIDC single sign-on

Each `mbx-web` instance manages only the local sessions on its own machine — sessions are never synced across devices. To switch between multiple machines without interrupting running turns on either side, pass `--devices` or `--devices-file` with each instance's URL:

```json
[
  {"name": "workstation", "url": "https://workstation.example:8462/"},
  {"name": "laptop", "url": "https://laptop.example:8462/"}
]
```

When all instances share an optional OpenID Connect (OIDC) provider, signing in once covers every device automatically; local token sign-in remains available at `/?local=1` if the identity provider is offline.

### Sessions, subagents, and follow-up queueing

- **Antigravity subagents**: `mbx-web` reads child subagent metadata from `step_update.subagent_info` (stream-json), `conversation_summaries.db`, parent/child transcripts, and active tool runs, streams live `subagents` SSE events during active turns, deduplicates in-progress transcript tail steps against `active_run` while polling, and docks active or recently finished subagents above the composer (with live elapsed duration, current activity, and expandable details). Older historical subagents tuck away automatically into an on-demand subtitle pill so past turns do not clutter the composer. When a session has subagents, a top thread switcher (`Main chat` + each subagent pill) and per-card **View chat** buttons let you inspect any subagent's full live transcript (`GET /api/sessions/{id}/subagents/{subid}`) in place and switch back to the mother conversation cleanly without interrupting its stream, scroll position, or draft. Whenever any subagent is running or more than two are done, inactive subagents collapse into a greyscale-safe **`Done (N) ▾`** pill (and a collapsible **Done** section in the bottom dock) while keeping active and currently viewed subagents directly visible.
- **Follow-up message queue**: sending a message while a turn is active queues it server-side (`POST /api/sessions/{id}/queue`, `PATCH /api/sessions/{id}/queue/{qid}`, `DELETE /api/sessions/{id}/queue/{qid}`, `POST /api/sessions/{id}/queue/drain`, up to 20 per session). Queued messages can be edited inline (**Edit** → **Save**) or cancelled (**×**) before they run, and run in order after normal completion. Stop pauses existing queued messages until you choose **Send now** or remove them. If you send a correction while Stop is pending, it waits for the current turn to finish stopping. Keep the chat open until the correction sends. If cancellation fails or you switch chats, the correction stays in the draft.
- **Per-session drafts and isolation**: composer text and pending file attachments (images, PDFs, and plain-text/CSV/JSON documents) are stored per session (text persisted in `localStorage`, cleared on delete or sign-out). Hiding a tab preserves drafts saved in other chats by another tab. Switching sessions detaches the browser SSE reader without stopping the server-side turn, paints immediately from a 12-session in-memory LRU view cache when available, and refreshes in the background.
- **Inline visual embeds & same-tab file viewer**: `file://` links and Markdown images inside assistant replies resolve through authenticated read-only endpoints (`/api/files/raw`, `/api/files/preview`, `/api/files/sandbox`, `/api/files/open`, backed by `web/files.go`, `web/aiview/`, and `/aiview.js`) scoped to `--roots`, `--file-roots`, local agent artifact directories (`~/.gemini/antigravity-cli/brain`), and validated user-uploaded files inside `uploads/` (while keeping `dataDir`, `.tmp`/non-upload files, and HTML sandboxes on uploads strictly blocked), with symlink containment and a secret-path denylist. Images render as lazy thumbnails opening a swipeable lightbox, `.mp4`/`.webm`/`.mov` videos stream inline with HTTP `Range` support (`playsinline`, `preload="metadata"`), Markdown/text/code/folder links open in a same-tab reader (with `#L` line highlights and relative link navigation), and `.html` files render inside a `sandbox="allow-scripts allow-forms allow-popups"` opaque null-origin iframe (with one-tap **Open in browser** and **Copy link** buttons in the viewer header plus a `↗` link on chat HTML cards) backed by short-lived HMAC-signed project-scoped `/p/{token}/{rel...}` URLs so relative images, fonts, CSS, JS, JSON fetches, and relative HTML links work live while isolating cookies, `/api/*`, sibling repositories, and public network access.
- **Model and effort selection.** In **New chat**, the collapsed summary line shows the active model and effort (expand it to change). In an existing Codex or Grok chat, tap the model name in the header to change the model or effort. The installed Codex CLI supplies visible models and their supported reasoning efforts through [`model/list`](https://developers.openai.com/codex/app-server/#list-models-modellist) and reads configured defaults with `config/read`. Grok Build (`grok`) supplies models via `grok models` enriched with per-model reasoning efforts from `~/.grok/models_cache.json` (preferring the CLI's default when non-`"fast"`, otherwise the first non-`"fast"` model, never silently picking 2x fast tiers). Antigravity uses the subtitle picker populated by `agy models` and resolves its configured default from `~/.gemini/antigravity-cli/settings.json` so both the New chat picker and `Default (...)` option show the underlying model. All three catalogs pre-warm in parallel at startup and serve stale-while-revalidate with a 5-minute TTL so `/api/meta` stays fast; Codex and Grok surface a UI warning on refresh failure (keeping last known choices or CLI defaults when empty), while Antigravity logs refresh errors server-side and retries after 30 s when empty. Each queued message keeps its own model/effort choices. Switching settings at 100k or more context tokens shows a prefill notice.
- **Cross-agent peer consultation (`mbx consult` / `mbx-web consult`).** Run one or more unmodified official local CLIs (`agy`, `codex`, `grok`) in parallel (`mbx consult --agents grok,codex --cwd . --format json "Review web/"`) or continue a back-and-forth thread with `--resume <session_id>`. Consults default to `--mode read-only`, reject multi-agent `--mode edit`, cap nested recursion via `MBX_CONSULT_DEPTH`, support `--dry-run`, and never extract OAuth tokens or proxy raw model inference.
- **Context status indicator**: `mbx-web` shows a non-blocking, user-only context notice above the composer derived from the active session's latest assistant `usage`: `input_tokens + cache_read_tokens` for `agy`, and single-call `context_tokens` strictly for `codex` (matched from the local rollout's `last_token_usage`) and `grok` (parsed from `signature`- or `messageId`-tagged per-call usage lines, since end-of-turn totals are cumulative across tool calls; both display `<N> ctx · Cumulative ...`). It stays hidden below 160k tokens, shows a muted pill from 160k–179k, an amber notice with a one-click `New` button from 180k–399k, and a red warning from 400k upward. At 200k or more with no active turn and at least 15 minutes idle, it appends a cold-prefill hint. Notices dismiss per session and severity tier without blocking prompts or sending anything to the model.
- **Slash commands (`/`), skills (`$`), and non-interrupting usage popup.** Typing `/` at the start of the composer opens an autocomplete popover combining instant local commands (`/usage`, `/quota`, `/context`, `/skills`, `/model`, `/new`, `/clear`, `/settings`, `/config`, `/help`) with the active harness's prompt-mode slash commands (for Antigravity: `/plan`, `/goal`, `/compact`, `/grill-me`, `/boost`, `/swarm`, `/teamwork`, `/browser`, `/learn`, `/schedule`, `/btw`) and installed skills. Local popup/UI commands run immediately without interrupting active turns or queueing follow-up messages. Typing `$` anywhere in the composer opens a skill picker backed by `GET /api/skills` (loaded lazily on demand, cached 5 min client-side up to 24 entries, reading `SKILL.md` frontmatter from workspace `.agents/skills` / `.grok/skills` and the active harness's global skill directories with zero subprocesses) and inserts each harness's native invocation syntax (`$skill-name` for Codex, `/skill-name` for Antigravity and Grok). Clicking the header gauge button or running `/usage` opens the **Usage & limits** modal (`GET /api/usage`, strictly on demand with zero background polling, singleflight coalescing, 2-minute cache TTL, 15-second manual **Refresh** cooldown, 60-second error backoff preserving last known buckets as stale, and 30-minute caching for Grok's TUI-only status), showing current session token counts alongside live account quota windows from `agy usage --json`, Codex `app-server` (`account/rateLimits/read`, stripping account identifiers), and Grok session usage.
- **Find or start a chat.** Folders and chats sort top-to-bottom by recent activity. Above the folders, pinned cross-folder **Active now** (sorted newest-started first and held steady while runs stream output) and **Just finished** sections (sessions finished within 2 hours or transitioning active → done, up to 5 with **Show more**, folder chips, and **Clear**) keep active work immediately reachable. Under **Recent first**, each folder shows only conversations from the last 24 hours (capped at three, while always keeping running or selected chats visible) with a **Show older** / **Show more** button for older chats; folders with only older (>24h) chats start collapsed below recent folders. Searching or filtering to **Active** shows all matching items. Choose **Recently done** in the sort menu for a flat cross-folder timeline of finished conversations newest-finished first (each tagged with its folder). Archive or restore any session from the sidebar or header (stored under the **Archived** filter tab without deleting history), delete managed sessions safely (one tap for empty/unstarted chats, confirmation when messages exist), or use **Clean up** when empty unused chats are present. Search by title or path, filter by agent (`agy`, `codex`, `grok`) and status, and sort folders and chats by activity or name. Tap **+** beside a folder to start a chat in that folder and choose its agent (`agy`, `codex`, or `grok`) and model settings. **New chat** lets you pick any workspace folder as well.
- **Isolated Git worktrees.** For Git repositories, **New chat** offers an **Isolated git worktree** toggle (auto-selected whenever another session is already active in that repository) and an optional branch name (defaults to `wt/<slug>-<hex>` or `wt/<hex>`). Worktrees are created outside the main checkout under `<repo-parent>/.mbx-worktrees/<repo>/` (or beside `dataDir` when the repository itself is a root), copy opted-in local files listed in `.worktreeinclude`, and stay grouped under the main repository folder in the sidebar with a greyscale-safe branch badge (`GET /api/sessions/{id}/worktree` reports live dirty/unmerged state). Deleting a session removes its managed worktree and branch automatically only when clean and merged; worktrees with uncommitted changes or unmerged commits are preserved on disk and reported in the status bar.
- **Display settings, gestures, greyscale safety, and pagination**: the sidebar supports two-finger trackpad horizontal swipes (left → right opens, right → left closes) on both mobile drawers and collapsible desktop layouts. Status, selection, error, and harness cues are greyscale-safe (distinct shapes, icons, borders, and weights rather than color alone). Display settings (`⚙`) toggles compact `Activity` grouping of tool/reasoning steps (lazy-populated on open, covering live streaming, tool-only, and completed turns with sticky `Show`/`Hide` and bottom `Group steps` controls while keeping all assistant text replies visible outside `<details>`), status filters, and step timestamps. Markdown rendering supports indented, 4+ backtick, and `~~~` tilde fenced code blocks with automatic indent stripping. Session and subagent windows (`GET /api/sessions/{id}?limit=40&min_prose=3`) trim in-progress `agy` tail spans before slicing and expand backwards via `min_prose` (0–20; defaults to 3 actual prose messages up to 200 spans, with a 500-span fallback guaranteeing at least 1 actual message) so long tool bursts never hide recent user/assistant messages. Scrollback stays anchored while reading earlier messages during streaming, and the `Latest` jump button floats outside scroll flow.

### Design invariants

- Polling guards against active text selection (`hasActiveMessageSelection()`), skipping incremental message re-renders while the user selects text.
- After a successful turn, the server compares the Antigravity result or Codex `--output-last-message` with the streamed text. It appends a missing answer or completes a partial reply. Cancelled and failed turns skip recovery.
- The server stays a single Go standard-library binary with an embedded single-page static frontend, with no third-party dependencies, no duplicate SQLite state store, and no inline JavaScript.
- Child CLI processes run in their own process group (`Setpgid: true`); stopping a turn or receiving `SIGTERM` sends `SIGTERM` to `-pgid` with a 3-second `SIGKILL` fallback.
- On Unix, `SIGUSR1` drains active turns and queued follow-up messages before closing the HTTP listener and calling `syscall.Exec` in place.

### Graceful in-place reload

On Unix platforms, `mbx-web` supports zero-cutoff upgrades with `SIGUSR1`.
Replace the binary on disk atomically (`mv` or `install`), then send `SIGUSR1` to the running process:

```bash
kill -USR1 $(pgrep -x mbx-web)
```

When `SIGUSR1` arrives, `mbx-web` sets `reload_pending` to `true` on `GET /api/health` and waits until no active turns or queued follow-up messages remain.
After reaching idle, it waits a 350 ms grace window so open SSE clients receive the final `done` event; if another turn starts during that window, it waits until idle again.
It then closes the HTTP listener, waits for turn persistence to finish, and calls `syscall.Exec` on the binary path captured at startup (preferring `os.Args[0]` without dereferencing symlinks so symlinked launchers pick up upgraded binaries, falling back to `os.Executable()` with any trailing ` (deleted)` removed), preserving the PID.
Sending `SIGINT` or `SIGTERM` aborts a pending reload and shuts down immediately without re-executing.
Repeated `SIGUSR1` signals while draining are idempotent.

### Running under systemd (user service)

By default the server, agent CLIs and their builds share one memory budget. When concurrent builds exceed `MemoryHigh`, throttling can stall even `/api/health` and **Start session**. Size both limits for peak concurrent use, leaving room for other services. The example assumes a 16 GiB host with 6 GiB reserved for other workloads. `OOMPolicy=continue` lets surviving processes continue after an out-of-memory kill. It cannot guarantee that the server survives.

Check the live budget with `systemctl --user show mbx-web.service -p MemoryCurrent -p MemoryHigh -p MemoryMax`. On cgroup v2, inspect `memory.pressure` and the change in the `high` counter in `memory.events` under the unit’s cgroup. If the host has room, raise the limits with `systemctl --user set-property` without restarting active turns.

```ini
[Unit]
Description=Mobailmux Web/PWA Chat UI
After=network-online.target

[Service]
Type=simple
UMask=0077
ExecStart=%h/.local/bin/mbx-web --listen 127.0.0.1:7348
ExecReload=/bin/kill -USR1 $MAINPID
Restart=on-failure
RestartSec=3
MemoryHigh=8G
MemoryMax=10G
OOMPolicy=continue

[Install]
WantedBy=default.target
```

### Separate the web server from builds on Linux

On a host with cgroup v2, a systemd user manager and `systemd-run` supporting `--expand-environment=no`, install the supplied slice from the `web` directory. Adjust its limits to suit the host first. The example allows all agents together three CPU cores worth of time, starts reclaiming memory at 8 GiB and caps usage at 10 GiB. The web service stays outside that budget.

```bash
install -Dm644 mbxagents.slice "${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/mbxagents.slice"
systemctl --user daemon-reload
systemctl --user reload mbx-web.service
```

With the example unit above, reload waits for active and queued turns. Check `agent_scopes` in `/api/health` after reload. Each turn gets an equally weighted scope. Stop targets that scope, including tools that started a new process group. Scoped turns default `GOMAXPROCS`, `CARGO_BUILD_JOBS` and `RUST_TEST_THREADS` to 2 unless already set. A failed scope launch reports an error without retrying the prompt. Set `--agent-scopes=false` to use direct launches.

Tools that create separate systemd units can leave the budget. Prefer running builds directly. If a nested `systemd-run --user --scope` is necessary, add `--slice-inherit` to share the aggregate limits. That separate scope still has its own accounting and stop controls.

### Reading turn activity

The sidebar shows elapsed time, phase, tool steps and time since the last event for running chats. On Linux, CPU and memory appear in the sidebar and selected chat. Sampling runs every three seconds, and a visible client refreshes about every five seconds. CPU needs two samples and 100% means one core. Scope memory includes charged cache. Without a readable scope, process-tree estimates can count shared memory more than once. Samples stay in memory.

**May need terminal input** means a task appeared to wait on a terminal across at least 15 seconds of samples. Check the tool before stopping it. This hint can miss prompts or flag an intentional read. Mobailmux never reads or answers the prompt. A quiet turn alone does not trigger the warning.

For the optional integration tests, install the slice, make `playwright-core` and its matching Chromium available to Node and run `MBX_SCOPE_TEST=1 MBX_BROWSER_TEST=1 go test -race ./...`. These tests use disposable agents and a local test server.

## Remote HTTPS with Tailscale Serve

Keep `mbx-web` bound to loopback and expose it over HTTPS inside your tailnet using `tailscale serve`:

```bash
tailscale serve --bg --https=8462 http://127.0.0.1:7348
```

Use the `https://<host>.<tailnet>.ts.net:8462` URL printed by Tailscale. Trusted HTTPS is required for clipboard image paste and PWA installation on iOS Safari.

### Install on iPhone

1. Open the HTTPS Tailscale Serve URL in Safari.
2. Sign in with the token from `~/.config/mobailmux/web.token`.
3. Tap **Share** and choose **Add to Home Screen**.

## Security notes

- All API routes except `GET /api/health`, `GET /api/auth/info`, and `POST /api/auth/login` fail closed without a valid bearer token or derived `HttpOnly` session cookie (`Secure` is set automatically over HTTPS; local token login uses `SameSite=Strict`, OIDC login uses `SameSite=Lax` with `Sec-Fetch-Site: cross-site` rejection on state-changing requests).
- Workspace directories (`cwd`) are canonicalized with symlink resolution and restricted to `--roots`.
- File uploads are capped at 20 MiB, verified with MIME/UTF-8 sniffing (`png`, `jpeg`, `webp`, `gif`, `pdf`, `csv`, `tsv`, `txt`, `md`, `json`, `xml`, and `log` only; active HTML/JS and binary files are rejected), saved with `0600` permissions, and served behind auth with `X-Content-Type-Options: nosniff` (plus `Content-Security-Policy: default-src 'none'; sandbox` on non-image files). In the browser, large raster photos (>= 450 KiB) are resized client-side to at most 1920 px (JPEG 0.82) and uploaded with bounded concurrency (3 parallel uploads) so multi-photo mobile batches transfer fast. When reloading Antigravity transcripts (`USER_INPUT`), trailing attachment blocks written by `FormatAttachmentPrompt` are parsed back into `/api/uploads/{id}` image thumbnails and file chips instead of raw file paths. Download actions in the lightbox, file viewer, folder listing, and media shelf fetch via same-origin blobs and use the native Web Share sheet on iOS (falling back to a separate tab rather than navigating the standalone PWA WebView) so downloads never trap Home Screen PWAs. Codex receives only image paths via `--image` and reads non-image document paths from prompt text.
- Static caching relies on native HTTP caching rather than Service Worker fetch interception (which avoids iOS standalone PWA Service Worker suspension freezes; `/sw.js` is cleanup-only, deleting any legacy `mbx-web-shell-*` caches and unregistering itself). `/`, `/index.html`, `/sw.js`, and unversioned assets are served with `Cache-Control: no-cache` and strong `ETag` (`304 Not Modified`), while versioned bundles (`/app.js?v=...`, `/style.css?v=...`) use `Cache-Control: public, max-age=31536000, immutable`. The boot recovery watchdog (`static/boot.js`) is embedded inline in `index.html` and authorized by an exact CSP `'sha256-...'` hash (no `'unsafe-inline'`), so script-load failures or hangs on iOS wake always recover automatically with zero extra network dependency. Static text assets are pre-compressed at startup and JSON API responses use pooled gzip compression (SSE streams and binary uploads are never buffered/compressed). API responses carry `X-MBX-Shell` so open browser tabs and PWAs detect server upgrades automatically: idle windows verify `/api/health` reachability before self-reloading and reopening the active session transparently, while busy windows (typing, streaming, scrolled up, or in a modal/call) display a subtle `Update` pill in the header (plus a `Reload app` button and `MAJOR.MINOR.PATCH.<githash>` version in Display settings, set by `webAppVersion` in `web/auth.go`) without losing drafts or interrupting active turns.
