# mbx-web

`mbx-web` is a self-hosted, zero-dependency Go web and PWA chat interface for local AI coding agent CLIs (`agy` and `codex`). Static assets are embedded into a single binary with `//go:embed`.

## Build

Requires Go 1.24 or newer.

```bash
cd web
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o mbx-web .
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
| `--agy-bin` | `MBX_WEB_AGY_BIN` | `agy` |
| `--codex-bin` | `MBX_WEB_CODEX_BIN` | `codex` |
| `--init-token` | — | Create token file if missing and exit |

You can also pass a token directly with `MBX_WEB_TOKEN` (it is stripped from child CLI processes).

### Running under systemd (user service)

When running `mbx-web` as a `systemd --user` unit, remember that spawned agent CLIs (`agy`, `codex`) and any build/test tools they invoke run inside the same cgroup. Give the unit generous memory headroom and set `OOMPolicy=continue` so a memory-heavy child process never OOM-kills the `mbx-web` server itself:

```ini
[Unit]
Description=Mobailmux Web/PWA Chat UI
After=network-online.target

[Service]
Type=simple
UMask=0077
ExecStart=%h/.local/bin/mbx-web --listen 127.0.0.1:7348
Restart=on-failure
RestartSec=3
MemoryHigh=4G
MemoryMax=6G
OOMPolicy=continue

[Install]
WantedBy=default.target
```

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

- All API routes except `GET /api/health` and `POST /api/auth/login` fail closed without a valid bearer token or derived `HttpOnly; SameSite=Strict` session cookie (`Secure` is set automatically over HTTPS).
- Workspace directories (`cwd`) are canonicalized with symlink resolution and restricted to `--roots`.
- Image uploads are capped at 20 MiB, verified with MIME sniffing (`png`, `jpeg`, `webp`, `gif` only), saved with `0600` permissions, and served behind auth with `X-Content-Type-Options: nosniff`.
- The service worker caches the UI shell only and never caches `/api/*` responses.
