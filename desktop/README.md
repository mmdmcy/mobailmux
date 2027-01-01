# mbx-app

`mbx-app` is the standalone cross-platform desktop client for [`mbx-web`](../web/README.md). It renders `mbx-web` inside the operating system's native web view (`WKWebView` on macOS, `WebView2` on Windows, `WebKitGTK` on Linux) using [Wails](https://wails.io) v3.1.0, so Mobailmux runs as its own application process with its own icon, separate from any browser.

`desktop/` is its own Go module so `web/` stays standard-library only.

## Usage

```sh
mbx-app                                     # open configured or local mbx-web
mbx-app --url https://host.example:8462/    # open a specific server for this run
mbx-app --setup                             # open the connect/change-URL screen
mbx-app --print-target --format json        # inspect the resolved URL without opening a window
mbx-app version                             # print the build version
```

### Target resolution order

1. `--url URL` flag
2. `MBX_APP_URL` environment variable
3. Saved config (`app.json`):
   - Linux / macOS: `${XDG_CONFIG_HOME:-~/.config}/mobailmux/app.json`
   - Windows: `%APPDATA%\mobailmux\app.json` (falls back to `~/.config/mobailmux/app.json` if present)
4. Local `mbx-web` answering `200 OK` on `/api/health` at `MBX_WEB_LISTEN` (`127.0.0.1:7348` by default)
5. Built-in loopback connect screen (saves the entered URL to `app.json` with `0600` permissions)

Only `http://` and `https://` URLs with a hostname and no embedded credentials are accepted.

Example `app.json`:

```json
{
  "url": "https://host.example:8462/",
  "width": 1280,
  "height": 860
}
```

### Shortcuts

- `Cmd+R` / `Ctrl+R` / `F5`: reload
- `Cmd+Shift+R` / `Ctrl+Shift+R`: force reload
- `Cmd+Q` (macOS) / `Alt+F4` (Windows/Linux): quit Mobailmux only, without affecting any browser

### External links and HTML previews

Clicking any `target="_blank"` link (including **Open in browser** and `↗` HTML preview links in `mbx-web`) forwards the validated `http(s)` URL from the main frame to the operating system's default browser via `Browser.OpenURL` (resolving `/api/files/open` to a cookie-free scoped `/p/{token}/...` preview URL first). Messages from child iframes, non-`http(s)` schemes, and credentialed URLs are rejected.

## Build

```sh
chmod +x desktop/build.sh
desktop/build.sh linux          # target/desktop/mbx-app (cgo, GTK 3 + WebKitGTK 4.1)
desktop/build.sh linux-purego   # target/desktop/mbx-app (CGO_ENABLED=0, purego + GTK 3)
desktop/build.sh windows        # target/desktop/mbx-app.exe (CGO_ENABLED=0, WebView2 + embedded icon)
desktop/build.sh macos          # target/desktop/mbx-app-darwin-arm64 (cgo on macOS, purego on Linux)
desktop/build.sh macos-app      # target/desktop/Mobailmux.app (signed .app bundle with icon)
desktop/build.sh macos-install  # build in a temp dir and install to /Applications/Mobailmux.app (avoids duplicate Spotlight entries)
```

| Target | Build requirements | Runtime requirements |
|---|---|---|
| Linux (`linux`) | Go 1.26+, C compiler, `libgtk-3-dev`, `libwebkit2gtk-4.1-dev` | `libgtk-3-0`, `libwebkit2gtk-4.1-0` |
| Linux (`linux-purego`) | Go 1.26+ | `libgtk-3-0`, `libwebkit2gtk-4.1-0` |
| Windows (`windows`) | Go 1.26+ (`convert` + `x86_64-w64-mingw32-windres` optional for embedded `.ico`) | WebView2 runtime (built into Windows 10/11) |
| macOS (`macos` / `macos-app`) | Go 1.26+ (on macOS: Xcode CLI tools for cgo + `sips`/`iconutil`/`codesign`; on Linux: `CGO_ENABLED=0 -tags purego`) | macOS 14+ (`WKWebView`, built in) |

## Install on Linux

```sh
install -m 0755 target/desktop/mbx-app ~/.local/bin/mbx-app
install -Dm 0644 web/static/icon-512.png ~/.local/share/icons/hicolor/512x512/apps/mobailmux.png
install -Dm 0644 desktop/org.mobailmux.App.desktop ~/.local/share/applications/org.mobailmux.App.desktop
```

## Tests

```sh
cd desktop
go vet ./...
go test -count=1 ./...
```
