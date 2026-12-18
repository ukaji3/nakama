package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/ukaji3/nakama/internal/panel"
	"github.com/ukaji3/nakama/internal/service"
	"github.com/ukaji3/nakama/internal/version"
)

// The made-up values of the screenshots. They are the placeholders the
// documentation already uses: AWS's documentation account IDs, instance
// IDs of the 0123… form, and addresses from the documentation ranges
// 203.0.113.0/24 and 198.51.100.0/24 (RFC 5737). demo_test.go fails if
// anything else shows up.
const (
	demoAccount      = "111122223333"
	demoOtherAccount = "444455556666"
	demoAlias        = "work"
	demoOtherAlias   = "sandbox"
	demoIdentity     = "arn:aws:sts::" + demoAccount + ":assumed-role/Developer/user"
	demoOtherID      = "arn:aws:sts::" + demoOtherAccount + ":assumed-role/Developer/user"
	demoSignInURL    = "https://ap-northeast-1.signin.aws.amazon.com/v1/authorize?client_id=nakama-demo"
	demoCodeServer   = "4.150.0"
	demoNoCredential = "AWS credential resolution failed: the default credential chain returned an error and no `aws login` session (login_session) was found in the AWS config. " +
		"Run `nakama aws login` to sign in, run `aws sts get-caller-identity` to confirm your CLI authentication, or set AWS_PROFILE explicitly"
)

// demoTime is when the demo happens (shown in local time, which main
// fixes to Japan's).
var demoTime = time.Date(2026, 12, 1, 10, 0, 0, 0, time.FixedZone("JST", 9*60*60))

// demoBackend is the panel.Backend of the screenshots. Everything it
// returns is made up, and nothing touches AWS or the machine. The
// scenario changes its state between the screens: first a new account
// (not signed in, nothing created), then one in use (populate).
type demoBackend struct {
	version string

	mu        sync.Mutex
	signedIn  bool
	alias     string
	instances []service.InstanceSummary
	info      map[string]*service.InstanceInfo
	backups   []service.Backup
	acl       []service.ACLEntry
	profiles  []panel.Profile
	tunnels   []service.TunnelOverview
	ops       []service.Operation
	output    map[string]opOutput
	clock     time.Time
	opCount   int

	loginStarted   chan struct{}
	loginStartOnce sync.Once
	loginRelease   chan struct{}
	releaseOnce    sync.Once
}

// opOutput is what an operation wrote: its JSON result and its log.
type opOutput struct{ stdout, log string }

var _ panel.Backend = (*demoBackend)(nil)

// newDemoBackend is a new account: not signed in, nothing created.
func newDemoBackend(ver string) *demoBackend {
	return &demoBackend{
		version:      ver,
		info:         map[string]*service.InstanceInfo{},
		output:       map[string]opOutput{},
		clock:        demoTime,
		loginStarted: make(chan struct{}),
		loginRelease: make(chan struct{}),
	}
}

// waitLoginStarted waits until the panel asked for the AWS sign-in.
func (d *demoBackend) waitLoginStarted(ctx context.Context) error {
	select {
	case <-d.loginStarted:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for the sign-in to start: %w", ctx.Err())
	}
}

// releaseLogin lets the sign-in in progress finish (as AWS's callback
// would).
func (d *demoBackend) releaseLogin() { d.releaseOnce.Do(func() { close(d.loginRelease) }) }

// finishOperations marks the running operations as succeeded.
func (d *demoBackend) finishOperations() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.ops {
		if d.ops[i].State == service.OperationRunning {
			d.ops[i].State = service.OperationSucceeded
			d.ops[i].EndedAt = d.ops[i].StartedAt.Add(2 * time.Minute)
		}
	}
}

// populate turns the account into one in use: three instances, backups,
// addresses on the allowlist, two saved accounts, a port forward and a
// week of operations.
func (d *demoBackend) populate() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.signedIn, d.alias = true, demoAlias
	d.instances = []service.InstanceSummary{
		{Name: "dev01", Type: "vscode", InstanceID: "i-0123456789abcdef0", State: "running", InstanceType: "t3.medium"},
		{Name: "dev02", Type: "vscode", InstanceID: "i-0fedcba9876543210", State: "stopped", InstanceType: "t3.large"},
		{Name: "box01", Type: "bare", InstanceID: "i-0a1b2c3d4e5f60718", State: "stopped", InstanceType: "t4g.small"},
	}
	d.info = map[string]*service.InstanceInfo{
		"dev01": {Name: "dev01", InstanceID: "i-0123456789abcdef0", State: "running", InstanceType: "t3.medium",
			Kind: "vscode", CodeServerVersion: demoCodeServer, Password: "demo-password-0000"},
		"dev02": {Name: "dev02", InstanceID: "i-0fedcba9876543210", State: "stopped", InstanceType: "t3.large",
			Kind: "vscode", CodeServerVersion: demoCodeServer, Password: "demo-password-0000"},
		"box01": {Name: "box01", InstanceID: "i-0a1b2c3d4e5f60718", State: "stopped", InstanceType: "t4g.small", Kind: "bare"},
	}
	d.backups = []service.Backup{
		{Name: "dev01", Label: "before-update", Note: "更新の前に取ったもの", CreatedAt: "2026-11-30T00:00:30Z", State: "completed",
			SizeGiB: 20, SnapshotID: "snap-0123456789abcdef0", InstanceType: "t3.medium", Kind: "vscode"},
		{Name: "dev01", Label: "preupdate-2026-11-30-2305", CreatedAt: "2026-11-30T23:05:10Z", State: "completed",
			SizeGiB: 20, SnapshotID: "snap-0123456789abcdef1", InstanceType: "t3.medium", Kind: "vscode"},
		{Name: "old01", Label: "final", Note: "削除した環境の最後の状態", CreatedAt: "2026-11-20T09:00:00Z", State: "completed",
			SizeGiB: 30, SnapshotID: "snap-0123456789abcdef2", InstanceType: "t3.large", Kind: "vscode"},
	}
	d.acl = []service.ACLEntry{
		{CIDR: "203.0.113.10/32", AddedAt: "2026-11-29T00:00:15Z"},
		{CIDR: "198.51.100.0/24", AddedAt: "2026-11-02T03:00:00Z"},
	}
	d.profiles = []panel.Profile{
		{Active: true, AccountID: demoAccount, Alias: demoAlias, Identity: demoIdentity, Saved: "2026-12-01T09:00:00+09:00", Status: "valid"},
		{AccountID: demoOtherAccount, Alias: demoOtherAlias, Identity: demoOtherID, Saved: "2026-11-20T09:00:00+09:00", Status: "expired"},
	}
	d.tunnels = []service.TunnelOverview{{Name: "dev01", Status: &service.TunnelStatus{
		Name: "dev01", PID: 4242, StartedAt: demoTime.Add(-30 * time.Minute),
		Forwards: []service.ForwardStatus{
			{Spec: "44939:8080", Purpose: service.ForwardPurposeCodeServer, State: service.ForwardStateActive,
				Since: demoTime.Add(-30 * time.Minute), URL: "http://code-server.dev01.nakama.localhost:18888/"},
			{Spec: "39025:5476", Purpose: service.ForwardPurposeKiroCrew, State: service.ForwardStateIdle,
				Since: demoTime.Add(-20 * time.Minute), URL: "http://kirocrew.dev01.nakama.localhost:18888/"},
		},
	}}}
	day := 24 * time.Hour
	op := func(id, title, instance string, args []string, started time.Time, took time.Duration, state service.OperationState, code int) service.Operation {
		return service.Operation{ID: id, Title: title, Instance: instance, Args: append(args, "-o", "json"), StartedAt: started,
			Version: d.version, State: state, ExitCode: code, EndedAt: started.Add(took)}
	}
	d.ops = []service.Operation{
		op("20261201T005500Z-a1b2c3d4", "stop dev02", "dev02", []string{"aws", "stop", "dev02"}, demoTime.Add(-65*time.Minute), 40*time.Second, service.OperationSucceeded, 0),
		op("20261201T000500Z-b2c3d4e5", "update dev01", "dev01", []string{"aws", "update", "dev01", "--yes"}, demoTime.Add(-115*time.Minute), 6*time.Minute, service.OperationSucceeded, 0),
		op("20261130T010000Z-c3d4e5f6", "backup create dev01", "dev01", []string{"aws", "backup", "create", "dev01", "--label=before-update", "--note=更新の前に取ったもの"},
			demoTime.Add(-day-time.Hour), 3*time.Minute, service.OperationSucceeded, 0),
		op("20261129T020000Z-d4e5f6a7", "acl add", "", []string{"aws", "acl", "add"}, demoTime.Add(-2*day-time.Hour), 20*time.Second, service.OperationSucceeded, 0),
		op("20261127T010000Z-e5f6a7b8", "create dev02", "dev02", []string{"aws", "create", "dev02", "--instance-type=t3.large"}, demoTime.Add(-4*day), 2*time.Minute, service.OperationSucceeded, 0),
		op("20261126T010000Z-f6a7b8c9", "create box01", "box01", []string{"aws", "create", "box01", "--instance-type=t4g.small", "--bare"}, demoTime.Add(-5*day), 90*time.Second, service.OperationSucceeded, 0),
		op("20261125T010000Z-a7b8c9d0", "create dev01", "dev01", []string{"aws", "create", "dev01", "--instance-type=t3.medium"}, demoTime.Add(-6*day), 2*time.Minute, service.OperationSucceeded, 0),
		op("20261125T005000Z-b8c9d0e1", "init", "", []string{"aws", "init", "--yes"}, demoTime.Add(-6*day-10*time.Minute), 4*time.Minute, service.OperationSucceeded, 0),
	}
	d.ops[7].Exclusive = true
}

func (d *demoBackend) Account(context.Context) (*panel.Account, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.signedIn {
		return nil, errors.New(demoNoCredential)
	}
	return &panel.Account{AccountID: demoAccount, Identity: demoIdentity, Alias: d.alias}, nil
}

func (d *demoBackend) InvalidateCredentials() {}

// Login hands out the AWS sign-in address and waits until the scenario
// lets it finish (releaseLogin), as the real one waits for AWS's
// callback.
func (d *demoBackend) Login(ctx context.Context, req panel.LoginRequest, onAuthURL func(string)) (*panel.LoginResult, error) {
	onAuthURL(demoSignInURL)
	d.loginStartOnce.Do(func() { close(d.loginStarted) })
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-d.loginRelease:
	}
	alias := req.Alias
	if alias == "" {
		alias = demoAccount
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.signedIn, d.alias = true, alias
	d.profiles = []panel.Profile{{Active: true, AccountID: demoAccount, Alias: alias, Identity: demoIdentity,
		Saved: demoTime.Format(time.RFC3339), Status: "valid"}}
	return &panel.LoginResult{AccountID: demoAccount, Alias: alias, Identity: demoIdentity}, nil
}

func (d *demoBackend) Profiles(context.Context) ([]panel.Profile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]panel.Profile(nil), d.profiles...), nil
}

// RunQuick answers a profile change as the CLI would; the demo state
// stays as it is.
func (d *demoBackend) RunQuick(context.Context, []string) (string, error) {
	return `{"ok":true}`, nil
}

func (d *demoBackend) Instances(context.Context, bool) ([]service.InstanceSummary, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]service.InstanceSummary(nil), d.instances...), nil
}

func (d *demoBackend) Instance(_ context.Context, name string, withPassword bool) (*service.InstanceInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	i, ok := d.info[name]
	if !ok {
		return nil, fmt.Errorf("instance %q not found", name)
	}
	c := *i
	if !withPassword {
		c.Password = ""
	}
	return &c, nil
}

func (d *demoBackend) Backups(_ context.Context, name string) ([]service.Backup, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []service.Backup
	for _, b := range d.backups {
		if name == "" || b.Name == name {
			out = append(out, b)
		}
	}
	return out, nil
}

func (d *demoBackend) ACL(context.Context) ([]service.ACLEntry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]service.ACLEntry(nil), d.acl...), nil
}

func (d *demoBackend) Tunnels(context.Context) ([]service.TunnelOverview, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]service.TunnelOverview(nil), d.tunnels...), nil
}

func (d *demoBackend) SuggestTunnel(_ context.Context, name string) (*service.TunnelSuggestion, error) {
	return &service.TunnelSuggestion{Name: name, Ports: []service.ListeningPort{
		{Port: 3000, Address: "127.0.0.1", Process: "node", Spec: "3000:3000"},
		{Port: 5173, Address: "127.0.0.1", Process: "node", Spec: "5173:5173"},
	}, Command: "nakama aws tunnel " + name + " -L 3000:3000 -L 5173:5173"}, nil
}

func (d *demoBackend) Doctor(context.Context) *service.DoctorReport {
	checks := []service.DoctorCheck{
		{Name: "proxy", Status: service.CheckOK, Detail: "direct connection (no proxy configured)"},
		{Name: "tls", Status: service.CheckOK, Detail: "no TLS interception detected (public Amazon Trust Services chain)"},
		{Name: "credentials", Status: service.CheckOK, Detail: "account " + demoAccount + " as " + demoIdentity + ` (active nakama profile "` + demoAlias + `")`},
		{Name: "waf-allowlist", Status: service.CheckSkip,
			Detail: "no instance has CloudFront, so the allowlist is not used (code/kirocrew over SSM, shell, tunnel and ssh do not need it)"},
		{Name: "egress", Status: service.CheckOK, Detail: "gateway mode (recorded); NAT gateway nat-0123456789abcdef0 (available, egress IP 198.51.100.24)"},
		{Name: "capability: init", Status: service.CheckOK, Detail: "all 48 actions allowed"},
		{Name: "capability: create", Status: service.CheckOK, Detail: "all 20 actions allowed"},
		{Name: "capability: code", Status: service.CheckOK, Detail: "all 9 actions allowed"},
		{Name: "capability: kirocrew", Status: service.CheckOK, Detail: "all 9 actions allowed"},
		{Name: "capability: backup", Status: service.CheckOK, Detail: "all 8 actions allowed"},
		{Name: "capability: restore", Status: service.CheckOK, Detail: "all 24 actions allowed"},
		{Name: "capability: delete", Status: service.CheckOK, Detail: "all 27 actions allowed"},
		{Name: "tunnels", Status: service.CheckOK, Detail: "1 tunnel(s) healthy: dev01"},
		{Name: "version", Status: service.CheckOK, Detail: d.version + " is the latest release"},
	}
	r := &service.DoctorReport{Checks: checks}
	for _, c := range checks {
		switch c.Status {
		case service.CheckOK:
			r.OKs++
		case service.CheckWarn:
			r.Warns++
		case service.CheckFail:
			r.Fails++
		case service.CheckSkip:
			r.Skips++
		}
	}
	return r
}

func (d *demoBackend) CheckVersion(context.Context) version.CheckResult {
	return version.CheckResult{Current: d.version, Latest: d.version, Status: version.StatusUpToDate,
		URL: "https://github.com/ukaji3/nakama/releases/tag/" + d.version}
}

// OpenCode reports the first two steps of opening code-server and then
// waits until the browser leaves the page: the screenshot shows the
// page while it waits for the port forward. A real backend would hand
// back the form that signs the browser in.
func (d *demoBackend) OpenCode(ctx context.Context, _ string, _ panel.OpenOptions, progress func(panel.OpenStage)) (*panel.Navigation, error) {
	progress(panel.StageInstance)
	progress(panel.StageForward)
	<-ctx.Done()
	return nil, ctx.Err()
}

// OpenKiroCrew does what OpenCode does, for Kiro Crew.
func (d *demoBackend) OpenKiroCrew(ctx context.Context, _ string, _ panel.OpenOptions, progress func(panel.OpenStage)) (*panel.Navigation, error) {
	progress(panel.StageInstance)
	progress(panel.StageForward)
	<-ctx.Done()
	return nil, ctx.Err()
}

// StartOperation records the operation as running, with the first lines
// of the log the CLI would write.
func (d *demoBackend) StartOperation(_ context.Context, in service.OperationInput) (*service.Operation, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.opCount++
	d.clock = d.clock.Add(time.Minute)
	started := d.clock
	op := service.Operation{
		ID:    fmt.Sprintf("%s-demo%04d", started.UTC().Format("20060102T150405Z"), d.opCount),
		Title: in.Title, Instance: in.Instance, Exclusive: in.Exclusive, Args: in.Args,
		StartedAt: started, Version: d.version, State: service.OperationRunning,
	}
	d.ops = append([]service.Operation{op}, d.ops...)
	d.output[op.ID] = opOutput{log: demoLog(in.Args, started)}
	return &op, nil
}

// demoLog is the beginning of the log of a CLI command: what `create`
// writes up to the instance starting, or one line for anything else.
func demoLog(args []string, started time.Time) string {
	at := func(d time.Duration) string { return started.Add(d).Format("2006-01-02T15:04:05.000-07:00") }
	if len(args) >= 3 && args[0] == "aws" && args[1] == "create" {
		name, instanceType := args[2], "t3.medium"
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "--instance-type="); ok {
				instanceType = v
			}
		}
		lines := []string{
			fmt.Sprintf(`time=%s level=INFO msg="create: starting" name=%s instance_type=%s ebs_gib=20`, at(80*time.Millisecond), name, instanceType),
			fmt.Sprintf(`time=%s level=INFO msg="create: ami resolved" architecture=x86_64 ami_id=ami-0123456789abcdef0`, at(150*time.Millisecond)),
			fmt.Sprintf(`time=%s level=INFO msg="sg: created" sg_id=sg-0123456789abcdef0`, at(1100*time.Millisecond)),
			fmt.Sprintf(`time=%s level=INFO msg="eni: created" eni_id=eni-0123456789abcdef0`, at(1750*time.Millisecond)),
			fmt.Sprintf(`time=%s level=INFO msg="instance: launched" instance_id=i-0123456789abcdef0`, at(3500*time.Millisecond)),
			fmt.Sprintf(`time=%s level=INFO msg="instance: still pending" instance_id=i-0123456789abcdef0 state=pending`, at(3800*time.Millisecond)),
		}
		return strings.Join(lines, "\n") + "\n"
	}
	if len(args) < 2 {
		return ""
	}
	return fmt.Sprintf(`time=%s level=INFO msg="%s: starting"`+"\n", at(80*time.Millisecond), args[1])
}

func (d *demoBackend) Operations(context.Context) ([]service.Operation, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]service.Operation(nil), d.ops...), nil
}

func (d *demoBackend) Operation(_ context.Context, id string) (*service.Operation, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, o := range d.ops {
		if o.ID == id {
			return &o, nil
		}
	}
	return nil, service.ErrUnknownOperation
}

func (d *demoBackend) OperationOutput(id string) (string, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	o := d.output[id]
	return o.stdout, o.log, nil
}

// CancelOperation marks the operation as cancelled.
func (d *demoBackend) CancelOperation(_ context.Context, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.ops {
		if d.ops[i].ID == id && d.ops[i].State == service.OperationRunning {
			d.ops[i].State, d.ops[i].ExitCode, d.ops[i].EndedAt = service.OperationCancelled, 130, d.clock
			return nil
		}
	}
	return service.ErrUnknownOperation
}

// demoPrompt is the shell prompt of the demo (Ubuntu's default colors).
// The host name has the form EC2 gives, with an address from the
// documentation range 192.0.2.0/24.
const demoPrompt = "\x1b[01;32mubuntu@ip-192-0-2-10\x1b[00m:\x1b[01;34m~\x1b[00m$ "

// demoShellTranscript is what the demo shell shows at once: commands
// with colored output and Japanese text, as a session of
// `nakama aws shell` would.
var demoShellTranscript = strings.Join([]string{
	"\r\nStarting session with SessionId: user-0123456789abcdef0\r\n",
	"Welcome to Ubuntu 24.04.3 LTS (GNU/Linux 6.14.0-1015-aws x86_64)\r\n\r\n",
	demoPrompt + "ls\r\n",
	"README.md  \x1b[01;34mprojects\x1b[0m  \x1b[01;32msetup.sh\x1b[0m  \x1b[01;34mドキュメント\x1b[0m\r\n",
	demoPrompt + "echo \"こんにちは、nakama\"\r\n",
	"こんにちは、nakama\r\n",
	demoPrompt + "git -C projects/app status --short\r\n",
	" \x1b[31mM\x1b[m src/main.go\r\n",
	"\x1b[31m??\x1b[m docs/メモ.md\r\n",
	demoPrompt,
}, "")

// OpenShell starts the demo shell: the transcript, then it echoes what
// is typed, with a new prompt on Enter.
func (d *demoBackend) OpenShell(_ context.Context, _ string, out io.Writer, _, _ int) (panel.Shell, error) {
	sh := &demoShell{out: out, done: make(chan struct{})}
	_, _ = io.WriteString(out, demoShellTranscript)
	return sh, nil
}

// demoShell is the panel.Shell of the demo.
type demoShell struct {
	out       io.Writer
	done      chan struct{}
	closeOnce sync.Once
}

func (s *demoShell) Write(p []byte) error {
	echo := strings.ReplaceAll(string(p), "\r", "\r\n"+demoPrompt)
	_, err := io.WriteString(s.out, echo)
	return err
}

func (s *demoShell) Resize(int, int) {}

func (s *demoShell) Close() { s.closeOnce.Do(func() { close(s.done) }) }

func (s *demoShell) Done() <-chan struct{} { return s.done }

func (s *demoShell) Err() error { return nil }
