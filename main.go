// Command tend-ui is the standalone rich session surface for TEND: a webview
// shell that attaches to the tend daemon over its socket as a peer client. It
// serves its own UI from an in-process loopback server and renders richer
// content than a terminal can (see global ADR G-0006). This is the
// shell; the daemon client and session surfaces land in later work.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"runtime"

	webview "github.com/webview/webview_go"

	"github.com/dusto/tend/api"

	"github.com/dusto/tend-ui/internal/bridge"
	"github.com/dusto/tend-ui/internal/collab"
	"github.com/dusto/tend-ui/internal/control"
	"github.com/dusto/tend-ui/internal/preview"
	"github.com/dusto/tend-ui/internal/session"
	"github.com/dusto/tend-ui/internal/timeline"
	"github.com/dusto/tend-ui/internal/ui"
	"github.com/dusto/tend-ui/internal/version"
)

func init() {
	// GTK/WebKit must be driven from the OS main thread. Without this the main
	// goroutine can migrate threads and the process crashes on window close with
	// heap corruption (verified in the webview spike, tend-du1.11).
	runtime.LockOSThread()
}

func main() {
	handled, err := handleArgs(os.Args[1:], os.Stdout, os.Stderr)
	if err != nil {
		os.Exit(2)
	}
	if handled {
		return
	}
	if err := run(); err != nil {
		log.Fatalf("tend-ui: %v", err)
	}
}

func handleArgs(args []string, stdout, stderr io.Writer) (bool, error) {
	fs := flag.NewFlagSet("tend-ui", flag.ContinueOnError)
	fs.SetOutput(stderr)
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		return false, err
	}
	if *showVersion {
		if _, err := fmt.Fprintf(stdout, "tend-ui %s\n", version.Version); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// run wires the bridge, the loopback server, and the webview, and blocks in the
// webview loop until the window closes. Split from main so its defers (cancel,
// server close, webview destroy) run — a log.Fatalf in main would skip them.
func run() error {
	// Follow the daemon for the launch directory: the workspace stream (activity
	// feed) and the auto-picked session's stream (timeline), each fanned out to an
	// SSE endpoint. Both reconnect on their own, so tend-ui opens whether or not
	// the daemon is up yet.
	evHub := bridge.NewHub[api.Event]()
	tlHub := bridge.NewHub[string]()
	collabHub := bridge.NewHub[collab.Update]()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolving working directory: %w", err)
	}
	// The sandbox: a separate loopback origin that renders agent-authored rich
	// artifacts (HTML, SVG) with no path back to the shell or daemon (G-0006 R4).
	prev, err := preview.NewServer()
	if err != nil {
		return err
	}
	defer func() { _ = prev.Close() }()

	tl := timeline.NewWithPreview(dir, tlHub, prev)
	lister := session.NewLister(dir)
	defer func() { _ = lister.Close() }()
	ctl := control.New(dir)
	defer func() { _ = ctl.Close() }()
	wsBridge := bridge.New(dir, evHub)
	collabTracker := collab.NewTracker(collabHub)
	collabWatcher := collab.NewWatcher(dir, collabTracker)
	defer func() { _ = collabWatcher.Close() }()
	collabTracker.SetFetcher(collabWatcher)
	tl.SetEventSink(func(ev api.Event, isReplay bool) {
		if !isReplay {
			_, _ = collabTracker.HandleEvent(ev)
		}
	})
	go wsBridge.Run(ctx)
	go tl.Run(ctx)
	go collabTracker.RunEventBridge(ctx, evHub)
	go collabWatcher.Run(ctx)

	srv, err := ui.NewServer(evHub, tlHub, lister, tl, wsBridge, ctl,
		ui.WithCollab(collabTracker, collabHub),
		ui.WithCollabWatcher(collabWatcher),
	)
	if err != nil {
		return err
	}
	defer func() { _ = srv.Close() }()

	// Inspector off by default (keeps WebKit teardown clean and quiet);
	// TENDUI_DEBUG=1 opens the WebKitGTK inspector for development.
	w := webview.New(os.Getenv("TENDUI_DEBUG") != "")
	defer w.Destroy()
	w.SetTitle("tend-ui")
	w.SetSize(1100, 760, webview.HintNone)
	w.Navigate(srv.Base())
	w.Run()
	return nil
}
