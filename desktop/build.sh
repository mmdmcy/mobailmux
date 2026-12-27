#!/usr/bin/env bash
# Build mbx-app, the Wails v3 desktop client for mbx-web, into target/desktop/.
#
# Targets:
#   linux          target/desktop/mbx-app             (cgo, GTK 3 + WebKitGTK 4.1)
#   linux-purego   target/desktop/mbx-app             (CGO_ENABLED=0, purego + GTK 3)
#   windows        target/desktop/mbx-app.exe         (CGO_ENABLED=0, WebView2, embedded icon)
#   macos          target/desktop/mbx-app-darwin-arm64 (native cgo on macOS; purego from Linux)
#   macos-app      target/desktop/Mobailmux.app       (complete macOS .app bundle)
#   macos-install  /Applications/Mobailmux.app        (build in temp dir and install without leaving a duplicate .app)
#
# Without arguments, builds linux, windows, and macos.
set -euo pipefail

script_dir="$(cd "$(dirname "$0")" && pwd)"
repo_root="$(cd "$script_dir/.." && pwd)"
out_dir="$repo_root/target/desktop"
icon_png="$repo_root/web/static/icon-512.png"

version="dev"
if git -C "$repo_root" rev-parse --short HEAD >/dev/null 2>&1; then
  version="$(git -C "$repo_root" log -1 --format=%cd --date=format:%Y.%m.%d)-$(git -C "$repo_root" rev-parse --short=10 HEAD)"
fi
ldflags="-s -w -X main.Version=$version"

mkdir -p "$out_dir"
if [[ -f "$icon_png" ]]; then
  cp -f "$icon_png" "$script_dir/icon.png"
fi

build_windows_syso() {
  local tmp_dir="$1"
  local ico_file="$tmp_dir/mobailmux.ico"
  local rc_file="$tmp_dir/resource.rc"
  if ! command -v convert >/dev/null 2>&1 || ! command -v x86_64-w64-mingw32-windres >/dev/null 2>&1; then
    return 0
  fi
  convert "$script_dir/icon.png" -define icon:auto-resize=256,128,64,48,32,16 "$ico_file"
  printf '1 ICON "%s"\n' "$ico_file" > "$rc_file"
  x86_64-w64-mingw32-windres -F pe-x86-64 "$rc_file" -O coff -o "$script_dir/resource_windows_amd64.syso"
}

build_macos_icns() {
  local out_icns="$1"
  local tmp_dir="$2"
  if command -v iconutil >/dev/null 2>&1 && command -v sips >/dev/null 2>&1; then
    local iconset="$tmp_dir/mobailmux.iconset"
    mkdir -p "$iconset"
    for sz in 16 32 128 256 512; do
      sips -z "$sz" "$sz" "$script_dir/icon.png" --out "$iconset/icon_${sz}x${sz}.png" >/dev/null
      local sz2=$((sz * 2))
      if (( sz2 <= 512 )); then
        sips -z "$sz2" "$sz2" "$script_dir/icon.png" --out "$iconset/icon_${sz}x${sz}@2x.png" >/dev/null
      fi
    done
    iconutil -c icns "$iconset" -o "$out_icns"
  fi
}

if (( $# == 0 )); then
  set -- linux windows macos
fi

cd "$script_dir"

for target in "$@"; do
  case "$target" in
    linux)
      CGO_ENABLED=1 GOOS=linux go build -trimpath -tags gtk3 -ldflags "$ldflags" -o "$out_dir/mbx-app" .
      echo "$out_dir/mbx-app"
      ;;
    linux-purego)
      CGO_ENABLED=0 GOOS=linux go build -trimpath -tags "purego gtk3" -ldflags "$ldflags" -o "$out_dir/mbx-app" .
      echo "$out_dir/mbx-app"
      ;;
    windows)
      tmp_win="$(mktemp -d)"
      trap 'rm -rf "$tmp_win" "$script_dir/resource_windows_amd64.syso"' EXIT
      build_windows_syso "$tmp_win"
      CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "$ldflags -H windowsgui" -o "$out_dir/mbx-app.exe" .
      rm -rf "$tmp_win" "$script_dir/resource_windows_amd64.syso"
      trap - EXIT
      echo "$out_dir/mbx-app.exe"
      ;;
    macos)
      if [[ "$(uname -s)" == "Darwin" ]]; then
        CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$ldflags" -o "$out_dir/mbx-app-darwin-arm64" .
      else
        CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -tags purego -ldflags "$ldflags" -o "$out_dir/mbx-app-darwin-arm64" .
      fi
      echo "$out_dir/mbx-app-darwin-arm64"
      ;;
    macos-app)
      bin_path="$out_dir/mbx-app-darwin-arm64"
      if [[ ! -x "$bin_path" ]]; then
        "$script_dir/build.sh" macos >/dev/null
      fi
      app_dir="$out_dir/Mobailmux.app"
      rm -rf "$app_dir"
      mkdir -p "$app_dir/Contents/MacOS" "$app_dir/Contents/Resources"
      cp -f "$bin_path" "$app_dir/Contents/MacOS/Mobailmux"
      chmod 0755 "$app_dir/Contents/MacOS/Mobailmux"
      tmp_mac="$(mktemp -d)"
      build_macos_icns "$app_dir/Contents/Resources/mobailmux.icns" "$tmp_mac"
      rm -rf "$tmp_mac"
      cat > "$app_dir/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleExecutable</key><string>Mobailmux</string>
  <key>CFBundleIdentifier</key><string>org.mobailmux.App</string>
  <key>CFBundleName</key><string>Mobailmux</string>
  <key>CFBundleDisplayName</key><string>Mobailmux</string>
  <key>CFBundleVersion</key><string>${version}</string>
  <key>CFBundleShortVersionString</key><string>${version}</string>
  <key>CFBundleIconFile</key><string>mobailmux</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>LSMinimumSystemVersion</key><string>14.0</string>
  <key>NSHighResolutionCapable</key><true/>
</dict></plist>
PLIST
      if command -v codesign >/dev/null 2>&1; then
        codesign --force --sign - "$app_dir" >/dev/null 2>&1
      fi
      echo "$app_dir"
      ;;
    macos-install)
      if [[ "$(uname -s)" != "Darwin" ]]; then
        printf 'build.sh: macos-install must be run on macOS\n' >&2
        exit 2
      fi
      tmp_inst="$(mktemp -d)"
      trap 'rm -rf "$tmp_inst"' EXIT
      CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "$ldflags" -o "$tmp_inst/Mobailmux" .
      stage_app="$tmp_inst/Mobailmux.app"
      mkdir -p "$stage_app/Contents/MacOS" "$stage_app/Contents/Resources"
      mv -f "$tmp_inst/Mobailmux" "$stage_app/Contents/MacOS/Mobailmux"
      chmod 0755 "$stage_app/Contents/MacOS/Mobailmux"
      build_macos_icns "$stage_app/Contents/Resources/mobailmux.icns" "$tmp_inst"
      cat > "$stage_app/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleExecutable</key><string>Mobailmux</string>
  <key>CFBundleIdentifier</key><string>org.mobailmux.App</string>
  <key>CFBundleName</key><string>Mobailmux</string>
  <key>CFBundleDisplayName</key><string>Mobailmux</string>
  <key>CFBundleVersion</key><string>${version}</string>
  <key>CFBundleShortVersionString</key><string>${version}</string>
  <key>CFBundleIconFile</key><string>mobailmux</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>LSMinimumSystemVersion</key><string>14.0</string>
  <key>NSHighResolutionCapable</key><true/>
</dict></plist>
PLIST
      codesign --force --sign - "$stage_app" >/dev/null 2>&1
      install_dest="/Applications/Mobailmux.app"
      backup_dir="${XDG_CONFIG_HOME:-$HOME/.config}/mobailmux"
      backup_path="$backup_dir/Mobailmux.app.bak-$(date +%Y-%m-%d)"
      if [[ -d "$install_dest" && ! -e "$backup_path" ]]; then
        mkdir -p "$backup_dir"
        cp -a "$install_dest" "$backup_path"
      fi
      rm -rf "$install_dest"
      cp -a "$stage_app" "$install_dest"
      codesign --verify --deep --strict "$install_dest"
      rm -rf "$tmp_inst"
      trap - EXIT
      echo "$install_dest"
      ;;
    *)
      printf 'build.sh: unknown target %q (expected linux, linux-purego, windows, macos, macos-app, or macos-install)\n' "$target" >&2
      exit 2
      ;;
  esac
done
