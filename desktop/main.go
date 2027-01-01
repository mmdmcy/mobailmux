// mbx-app is the standalone cross-platform desktop client for mbx-web.
//
// It wraps the operating system's native web view (WKWebView on macOS,
// WebView2 on Windows, WebKitGTK on Linux) via Wails v3 so Mobailmux runs as
// its own application process with its own icon, separate from any browser.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"runtime"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// Version is set at build time via -ldflags="-X main.Version=...".
var Version = "dev"

//go:embed icon.png
var appIcon []byte

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Println("mbx-app", Version)
		return
	}

	var (
		flagURL     string
		flagConfig  string
		flagSetup   bool
		flagPrint   bool
		flagFormat  string
		flagVersion bool
	)
	fs := flag.NewFlagSet("mbx-app", flag.ContinueOnError)
	fs.StringVar(&flagURL, "url", "", "mbx-web URL to open (overrides MBX_APP_URL and app.json)")
	fs.StringVar(&flagConfig, "config", "", "path to app.json config file")
	fs.BoolVar(&flagSetup, "setup", false, "open the connect/server URL screen")
	fs.BoolVar(&flagPrint, "print-target", false, "print the resolved target and exit without opening a window")
	fs.StringVar(&flagFormat, "format", "text", "output format for --print-target: text or json")
	fs.BoolVar(&flagVersion, "version", false, "print version and exit")
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: mbx-app [flags]\n\nDesktop client for mbx-web.\n\nFlags:\n")
		fs.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nExamples:\n")
		fmt.Fprintf(os.Stderr, "  mbx-app\n")
		fmt.Fprintf(os.Stderr, "  mbx-app --url https://host.example:8462/\n")
		fmt.Fprintf(os.Stderr, "  mbx-app --setup\n")
		fmt.Fprintf(os.Stderr, "  mbx-app --print-target --format json\n")
	}
	if err := fs.Parse(os.Args[1:]); err != nil {
		if err == flag.ErrHelp {
			return
		}
		os.Exit(2)
	}
	if flagVersion {
		fmt.Println("mbx-app", Version)
		return
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "mbx-app: unexpected argument %q\n", fs.Arg(0))
		os.Exit(2)
	}

	homeDir, _ := os.UserHomeDir()
	userCfgDir, _ := os.UserConfigDir()
	cfgPath := ResolveConfigPath(flagConfig, os.Getenv("XDG_CONFIG_HOME"), homeDir, userCfgDir, runtime.GOOS)

	target, err := ResolveTarget(context.Background(), TargetOptions{
		FlagURL:    flagURL,
		EnvURL:     os.Getenv("MBX_APP_URL"),
		ConfigPath: cfgPath,
		WebListen:  os.Getenv("MBX_WEB_LISTEN"),
		ForceSetup: flagSetup,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "mbx-app: %v\n", err)
		os.Exit(1)
	}

	if flagPrint {
		if flagFormat == "json" {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(target); err != nil {
				fmt.Fprintf(os.Stderr, "mbx-app: %v\n", err)
				os.Exit(1)
			}
			return
		}
		if target.NeedsSetup {
			fmt.Printf("setup (config: %s, local: %s)\n", target.ConfigPath, target.LocalURL)
			return
		}
		fmt.Printf("%s (%s)\n", target.URL, target.Source)
		return
	}

	openURL := target.URL
	var stopSetup func()
	if target.NeedsSetup {
		token, err := newCSRFToken()
		if err != nil {
			log.Fatalf("mbx-app: generate token: %v", err)
		}
		setupURL, stop, err := startSetupServer(&setupHandler{
			configPath: target.ConfigPath,
			localURL:   target.LocalURL,
			initialURL: target.URL,
			csrfToken:  token,
		})
		if err != nil {
			log.Fatalf("mbx-app: start setup page: %v", err)
		}
		openURL = setupURL
		stopSetup = stop
	}

	var app *application.App
	app = application.New(application.Options{
		Name:        "Mobailmux",
		Description: "Desktop client for Mobailmux web",
		Icon:        appIcon,
		Linux:       application.LinuxOptions{ApplicationID: "org.mobailmux.App"},
		Mac:         application.MacOptions{ApplicationShouldTerminateAfterLastWindowClosed: true},
		RawMessageHandler: func(_ application.Window, message string, originInfo *application.OriginInfo) {
			isMainFrame := originInfo == nil || originInfo.IsMainFrame
			if targetURL, ok := parseOpenURLMessage(message, isMainFrame); ok {
				if err := app.Browser.OpenURL(targetURL); err != nil {
					log.Printf("mbx-app: open external URL: %v", err)
				}
			}
		},
		OnShutdown: func() {
			if stopSetup != nil {
				stopSetup()
			}
		},
	})

	app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:              "Mobailmux",
		Width:              target.Width,
		Height:             target.Height,
		MinWidth:           minWindowWidth,
		MinHeight:          minWindowHeight,
		URL:                openURL,
		JS:                 externalLinkBridgeJS,
		BackgroundColour:   application.NewRGBA(15, 17, 21, 255),
		ZoomControlEnabled: true,
		KeyBindings: map[string]func(window application.Window){
			"F5": func(w application.Window) {
				if wv, ok := w.(*application.WebviewWindow); ok {
					wv.Reload()
				}
			},
			"CmdOrCtrl+r": func(w application.Window) {
				if wv, ok := w.(*application.WebviewWindow); ok {
					wv.Reload()
				}
			},
			"CmdOrCtrl+Shift+r": func(w application.Window) {
				if wv, ok := w.(*application.WebviewWindow); ok {
					wv.ForceReload()
				}
			},
		},
	})

	if err := app.Run(); err != nil {
		log.Fatalf("mbx-app: %v", err)
	}
}
