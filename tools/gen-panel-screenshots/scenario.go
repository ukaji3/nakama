package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/ukaji3/nakama/internal/panel"
	"github.com/ukaji3/nakama/internal/service"
)

// demoPanel is the real control panel served with the demo backend on a
// loopback port. It answers for control.nakama.localhost:<that port>,
// like a panel behind the router.
type demoPanel struct {
	app  *panel.Server
	demo *demoBackend
	port int
	srv  *http.Server
	ln   net.Listener
}

// startDemoPanel serves the panel on 127.0.0.1 (a free port).
func startDemoPanel(ver string) (*demoPanel, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := newDemoPanel(ver, ln.Addr().(*net.TCPAddr).Port)
	p.ln = ln
	p.srv = &http.Server{Handler: p.app.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = p.srv.Serve(ln) }()
	return p, nil
}

// newDemoPanel is the panel for routerPort without a listener (tests
// serve its handler themselves).
func newDemoPanel(ver string, routerPort int) *demoPanel {
	demo := newDemoBackend(ver)
	app := panel.New(panel.Config{RouterPort: routerPort, Version: ver, Backend: demo})
	return &demoPanel{app: app, demo: demo, port: routerPort}
}

// origin is the panel's address, as the browser sees it.
func (p *demoPanel) origin() string { return service.PanelOrigin(p.port) }

// signInURL mints the one-time address `nakama ui` would open.
func (p *demoPanel) signInURL() (string, error) {
	code, err := p.app.NewSignInCode()
	if err != nil {
		return "", err
	}
	return panel.SignInURL(p.port, code), nil
}

func (p *demoPanel) close() {
	if p.srv != nil {
		_ = p.srv.Close()
	}
}

// scene is what a shot works with.
type scene struct {
	tab   *tab
	panel *demoPanel
}

func (s *scene) open(ctx context.Context, path string) error {
	return s.tab.navigate(ctx, s.panel.origin()+path)
}

// shot is one screenshot: do brings the browser to the screen, which
// must then show expect.
type shot struct {
	// name is the file name without ".png" (docs/tutorial/img/<name>.png).
	name string
	// expect is a text of the screen, waited for before the capture.
	expect string
	// streaming is set for a page that is still loading when it is
	// taken (opening code-server).
	streaming bool
	// top crops the image at the top of the element it matches (a
	// little above it) instead of the top of the page; bottom crops it
	// at the bottom of the element it matches instead of the footer.
	top, bottom string
	do          func(ctx context.Context, s *scene) error
}

// steps runs fs in order, stopping at the first error.
func steps(fs ...func() error) error {
	for _, f := range fs {
		if err := f(); err != nil {
			return err
		}
	}
	return nil
}

// shots are the screens of the tutorial, in the order a new user meets
// them: the first ones run against a new account (signing in, init,
// create), the rest against one in use. Each shot starts where the
// previous one ended.
var shots = []shot{
	{
		name:   "browser-signin",
		expect: "AWS にログイン",
		do: func(ctx context.Context, s *scene) error {
			return s.open(ctx, "/")
		},
	},
	{
		name:   "browser-login-waiting",
		expect: "ログインを完了しています",
		do: func(ctx context.Context, s *scene) error {
			// The button sends the browser to AWS's sign-in page (which
			// this browser cannot reach); AWS would send it back to
			// /login/done.
			return steps(
				func() error { return s.tab.fill(ctx, `input[name="alias"]`, demoAlias) },
				func() error { return s.tab.click(ctx, `form[action="/login"] button[type="submit"]`) },
				func() error { return s.panel.demo.waitLoginStarted(ctx) },
				func() error { return s.open(ctx, "/login/done?login=ok") },
			)
		},
	},
	{
		name:   "browser-first-home",
		expect: "でログインしました",
		do: func(ctx context.Context, s *scene) error {
			// The waiting page reloads itself every second and moves on
			// to the list once the sign-in finished.
			s.panel.demo.releaseLogin()
			return nil
		},
	},
	{
		name:   "browser-confirm-init",
		expect: "次のコマンドを実行します",
		do: func(ctx context.Context, s *scene) error {
			return steps(
				func() error { return s.open(ctx, "/system") },
				func() error { return s.tab.click(ctx, `form:has(input[name="action"][value="init"]) button`) },
			)
		},
	},
	{
		name:   "browser-create",
		expect: "インスタンスを作成",
		do: func(ctx context.Context, s *scene) error {
			return steps(
				// Run init, and let it finish before creating.
				func() error { return s.tab.click(ctx, `form[action="/run"] button.danger`) },
				func() error { return s.tab.waitPath(ctx, "/ops/") },
				func() error { s.panel.demo.finishOperations(); return nil },
				func() error { return s.open(ctx, "/create") },
				func() error { return s.tab.fill(ctx, `input[name="name"]`, "dev01") },
				func() error { return s.tab.fill(ctx, `input[name="instance_type"]`, "t3.medium") },
			)
		},
	},
	{
		name:   "browser-op-running",
		expect: "create dev01",
		do: func(ctx context.Context, s *scene) error {
			return steps(
				func() error { return s.tab.click(ctx, `form[action="/run"] button.primary`) },
				func() error { return s.tab.waitPath(ctx, "/ops/") },
				func() error { return s.tab.waitText(ctx, "instance: launched", true) },
			)
		},
	},
	{
		name:   "browser-home",
		expect: "最近の操作",
		do: func(ctx context.Context, s *scene) error {
			s.panel.demo.populate()
			return s.open(ctx, "/")
		},
	},
	{
		name:      "browser-opening",
		expect:    "dev01 の code-server を開いています",
		streaming: true,
		bottom:    "main",
		do: func(ctx context.Context, s *scene) error {
			return steps(
				func() error { return s.tab.click(ctx, `form[action="/open/code/dev01"] button`) },
				func() error {
					return s.tab.waitUntil(ctx, "the progress of opening", `document.querySelectorAll("ul.progress li").length >= 2`)
				},
			)
		},
	},
	{
		name:   "browser-instance",
		expect: "インスタンスを削除",
		bottom: `form:has(button[value="tunnel_restart"])`,
		do: func(ctx context.Context, s *scene) error {
			return s.open(ctx, "/instances/dev01")
		},
	},
	{
		// The lower half of the same page.
		name:   "browser-instance-backups",
		expect: "インスタンスを削除",
		top:    `h2:has(+ form input[name="action"][value="backup_create"])`,
		bottom: `form:has(input[name="action"][value="delete"])`,
		do:     func(context.Context, *scene) error { return nil },
	},
	{
		name:   "browser-confirm-delete",
		expect: "と入力してください",
		do: func(ctx context.Context, s *scene) error {
			return steps(
				func() error { return s.open(ctx, "/instances/dev02") },
				func() error { return s.tab.click(ctx, `form:has(input[name="action"][value="delete"]) button.danger`) },
			)
		},
	},
	{
		name:   "browser-backups",
		expect: "削除したインスタンスの分も含みます",
		do: func(ctx context.Context, s *scene) error {
			return s.open(ctx, "/backups")
		},
	},
	{
		name:   "browser-acl",
		expect: "許可リスト (CloudFront)",
		do: func(ctx context.Context, s *scene) error {
			return s.open(ctx, "/acl")
		},
	},
	{
		name:   "browser-profiles",
		expect: "AWS のアカウント",
		do: func(ctx context.Context, s *scene) error {
			return s.open(ctx, "/profiles")
		},
	},
	{
		name:   "browser-system",
		expect: "この端末のポート転送",
		do: func(ctx context.Context, s *scene) error {
			return s.open(ctx, "/system")
		},
	},
	{
		name:   "browser-doctor",
		expect: "capability: init",
		do: func(ctx context.Context, s *scene) error {
			return s.open(ctx, "/doctor")
		},
	},
	{
		name:   "browser-ops",
		expect: "履歴は 7 日間残ります",
		do: func(ctx context.Context, s *scene) error {
			return s.open(ctx, "/ops")
		},
	},
	{
		// The browser shell (Issue #167), last: its page asks before
		// it is left.
		name:   "browser-shell",
		expect: "shell dev01",
		do: func(ctx context.Context, s *scene) error {
			return steps(
				func() error { return s.open(ctx, "/") },
				func() error { return s.tab.click(ctx, `form[action="/open/shell/dev01"] button`) },
				func() error { return s.tab.waitPath(ctx, "/shell/") },
				func() error {
					return s.tab.waitUntil(ctx, "the shell's output", `document.querySelector("#shell-status").dataset.state === "connected" && `+
						`(document.querySelector(".xterm-rows") || {innerText: ""}).innerText.includes("docs/メモ.md")`)
				},
			)
		},
	},
}

// runShot brings the browser to the screen of sh and takes it.
func runShot(ctx context.Context, s *scene, sh shot) ([]byte, error) {
	if err := sh.do(ctx, s); err != nil {
		return nil, fmt.Errorf("%s: %w", sh.name, err)
	}
	if err := s.tab.waitText(ctx, sh.expect, !sh.streaming); err != nil {
		return nil, fmt.Errorf("%s: %w", sh.name, err)
	}
	img, err := s.tab.capturePage(ctx, sh.top, sh.bottom)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sh.name, err)
	}
	return img, nil
}
