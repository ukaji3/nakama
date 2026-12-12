// Command gen-panel-screenshots takes the screenshots of the nakama
// control panel that the tutorial shows (docs/tutorial/img/browser-*.png,
// Issue #162).
//
// It serves the real control panel (internal/panel) with a demo Backend
// that returns made-up data, drives headless Chrome through the screens
// a new user meets (signing in, AWS login, init, create, the instance
// list, opening code-server, the instance page, deleting, backups, the
// allowlist, accounts, system, doctor, the operation history), and
// writes one PNG per screen. No AWS call is made, and no request leaves
// the machine: Chrome resolves only the panel's own host name.
//
// The data is made up because the repository is public: screenshots of
// a real account would publish its account ID, instance IDs and
// addresses. The demo uses the placeholders the documentation already
// uses (account 111122223333, instances dev01 / dev02 / box01, addresses
// from 203.0.113.0/24 and 198.51.100.0/24), and every run shows the same
// screens.
//
// With -capture it loads one URL instead (the last argument) and saves
// it once it has rendered. That is for the screens nakama does not draw
// itself, code-server and Kiro Crew on a real (temporary) instance: pass
// it as the browser of `nakama aws code` / `nakama aws kirocrew`, which
// appends the address of its one-shot sign-in page, e.g.
//
//	go build -o bin/gen-panel-screenshots ./tools/gen-panel-screenshots
//	nakama aws code doc01 --local-port 18899 --browser \
//	  "$PWD/bin/gen-panel-screenshots -capture $PWD/docs/tutorial/img/browser-code-server.png -width 1280 -height 800 -wait-selector .monaco-workbench -settle 10s -timeout 4m -log $PWD/bin/capture.log"
//	nakama aws kirocrew doc01 --local-port 18898 --browser \
//	  "$PWD/bin/gen-panel-screenshots -capture $PWD/docs/tutorial/img/browser-kirocrew.png -width 1280 -height 800 -settle 15s -timeout 4m -log $PWD/bin/capture.log"
//
// (nakama splits the --browser command at spaces, so the paths must
// have none. --local-port keeps the router on 18888 out of it.) Delete
// the temporary instance afterwards.
//
// The image sizes depend on the fonts installed. After taking new
// images, run docs/tutorial/tools/check_tutorial.py: it reports every
// <img> whose width and height no longer match its image.
//
// Usage:
//
//	go run ./tools/gen-panel-screenshots [-out docs/tutorial/img] [-version v0.30.8] [-chrome <path>] [-only browser-home,...]
//	make screenshots
//
// It needs Chrome or Chromium (found on the PATH, or -chrome / $CHROME;
// a distribution's wrapper script may add flags of its own, so naming
// the browser binary itself is the safest) and a Japanese font such as
// Noto Sans CJK JP. Chrome runs with its home, profile, cache and
// temporary files in a new directory under $TMPDIR, removed at the end.
// The DevTools pipe it uses needs Linux or macOS.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type options struct {
	out, chrome, version, only string
	width, height              int
	scale                      float64
	timeout                    time.Duration
	keep                       bool

	capture, waitSelector, logFile string
	settle                         time.Duration
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "gen-panel-screenshots:", err)
		os.Exit(1)
	}
}

func parseFlags(args []string, stderr io.Writer) (*options, []string, error) {
	var o options
	fs := flag.NewFlagSet("gen-panel-screenshots", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.out, "out", filepath.Join("docs", "tutorial", "img"), "directory the PNG files go to")
	fs.StringVar(&o.chrome, "chrome", "", "Chrome or Chromium binary (default: $CHROME, then the PATH)")
	fs.StringVar(&o.version, "version", "dev", "version the panel shows (e.g. the latest release tag)")
	fs.StringVar(&o.only, "only", "", "comma-separated shot names to write (default: all)")
	fs.IntVar(&o.width, "width", 1100, "viewport width in CSS pixels")
	fs.IntVar(&o.height, "height", 760, "viewport height in CSS pixels")
	fs.Float64Var(&o.scale, "scale", 2, "device pixel ratio of the images")
	fs.DurationVar(&o.timeout, "timeout", 30*time.Second, "how long to wait for each page or element")
	fs.BoolVar(&o.keep, "keep", false, "keep Chrome's temporary directory (for debugging)")
	fs.StringVar(&o.capture, "capture", "", "instead of the panel, capture the URL given as the last argument into this PNG file")
	fs.StringVar(&o.waitSelector, "wait-selector", "", "with -capture: wait for an element matching this CSS selector")
	fs.DurationVar(&o.settle, "settle", 3*time.Second, "with -capture: how long to wait after the page is ready")
	fs.StringVar(&o.logFile, "log", "", "write progress and errors to this file instead of standard error")
	if err := fs.Parse(args); err != nil {
		return nil, nil, err
	}
	if o.width < 320 || o.height < 200 || o.scale < 1 || o.scale > 4 {
		return nil, nil, errors.New("-width must be at least 320, -height at least 200, and -scale from 1 to 4")
	}
	return &o, fs.Args(), nil
}

func run(ctx context.Context, args []string, stderr io.Writer) error {
	o, rest, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}
	logw := stderr
	if o.logFile != "" {
		f, err := os.Create(o.logFile) // #nosec G304 -- the log file the user named
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		logw = f
	}
	err = runMode(ctx, o, rest, logw)
	if err != nil && o.logFile != "" {
		logf(logw, "error: %v\n", err)
	}
	return err
}

func runMode(ctx context.Context, o *options, rest []string, logw io.Writer) error {
	// The panel shows times in local time; the tutorial is Japanese.
	time.Local = demoTime.Location()
	bin, err := findChrome(o.chrome)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "gps-")
	if err != nil {
		return err
	}
	if o.keep {
		logf(logw, "keeping %s\n", work)
	} else {
		defer func() { _ = os.RemoveAll(work) }()
	}
	if o.capture != "" {
		if len(rest) != 1 {
			return errors.New("-capture needs exactly one URL after the flags")
		}
		return captureURL(ctx, o, bin, work, rest[0], logw)
	}
	if len(rest) != 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(rest, " "))
	}
	return captureShots(ctx, o, bin, work, logw)
}

// selectedShots returns the names -only asks for (nil: all), failing on
// a name no shot has.
func selectedShots(only string) (map[string]bool, error) {
	if only == "" {
		return nil, nil
	}
	known := map[string]bool{}
	for _, sh := range shots {
		known[sh.name] = true
	}
	want := map[string]bool{}
	for _, n := range strings.Split(only, ",") {
		n = strings.TrimSuffix(strings.TrimSpace(n), ".png")
		if !known[n] {
			return nil, fmt.Errorf("-only: no shot is named %q", n)
		}
		want[n] = true
	}
	return want, nil
}

// captureShots runs every shot against the demo panel. Each shot starts
// where the previous one ended, so all of them run; -only limits the
// files written.
func captureShots(ctx context.Context, o *options, bin, work string, logw io.Writer) error {
	want, err := selectedShots(o.only)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(o.out, 0o750); err != nil { // #nosec G703 -- the output directory the user named
		return err
	}
	p, err := startDemoPanel(o.version)
	if err != nil {
		return err
	}
	defer p.close()
	// Only the panel's host name resolves: nothing else is reached,
	// even by mistake (the AWS sign-in page, a code-server address).
	b, err := startBrowser(ctx, bin, work, []string{"--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE control.nakama.localhost"})
	if err != nil {
		return err
	}
	defer b.close()
	t, err := b.openTab(ctx, o.width, o.height, o.scale, o.timeout)
	if err != nil {
		return err
	}
	signIn, err := p.signInURL()
	if err != nil {
		return err
	}
	if err := t.navigate(ctx, signIn); err != nil {
		return fmt.Errorf("sign in to the demo panel: %w", err)
	}
	s := &scene{tab: t, panel: p}
	for _, sh := range shots {
		img, err := runShot(ctx, s, sh)
		if err != nil {
			return err
		}
		if want != nil && !want[sh.name] {
			continue
		}
		if err := writeImage(filepath.Join(o.out, sh.name+".png"), img, logw); err != nil {
			return err
		}
	}
	return nil
}

// captureURL loads url, waits until it is ready and saves the viewport.
func captureURL(ctx context.Context, o *options, bin, work, url string, logw io.Writer) error {
	b, err := startBrowser(ctx, bin, work, nil)
	if err != nil {
		return err
	}
	defer b.close()
	t, err := b.openTab(ctx, o.width, o.height, o.scale, o.timeout)
	if err != nil {
		return err
	}
	logf(logw, "loading the page\n")
	if err := t.navigate(ctx, url); err != nil {
		return err
	}
	if o.waitSelector != "" {
		if err := t.waitUntil(ctx, "an element matching "+o.waitSelector,
			"document.readyState === 'complete' && document.querySelector("+jsString(o.waitSelector)+") !== null"); err != nil {
			return err
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(o.settle):
	}
	img, err := t.captureViewport(ctx)
	if err != nil {
		return err
	}
	return writeImage(o.capture, img, logw)
}

func writeImage(path string, img []byte, logw io.Writer) error {
	// A documentation image: readable by everyone, like the rest of the
	// checkout, at the path the user chose (-out or -capture).
	if err := os.WriteFile(path, img, 0o644); err != nil { // #nosec G306 G703 -- see above
		return err
	}
	logf(logw, "wrote %s (%d KiB)\n", path, (len(img)+1023)/1024)
	return nil
}

// logf reports progress. A progress line that cannot be written is not
// worth failing the run for.
func logf(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}
