package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The tests in this file execute the rendered update scripts with bash
// against stub commands, so that what reaches the Run Command stdout,
// stderr and the log on the instance is checked, not only the text of
// the script.

// updateStubs are the commands the update scripts call. Each records its
// arguments; NAKAMA_STUB_FAIL names one that must fail (exit 100), and
// NAKAMA_STUB_NOISE makes apt-get print that many bytes.
var updateStubs = map[string]string{
	"apt-get": `#!/bin/bash
echo "apt-get $*" >> "$NAKAMA_STUB_LOG"
if [ "$1" = dist-upgrade ] && [ -n "${NAKAMA_STUB_NOISE:-}" ]; then
  head -c "$NAKAMA_STUB_NOISE" /dev/zero | tr '\0' 'x'; echo
fi
if [ "${NAKAMA_STUB_FAIL:-}" = "apt-get $1" ]; then echo "E: stub apt-get $1 failed" >&2; exit 100; fi
echo "apt-get $1 done"
`,
	"fuser": `#!/bin/bash
exit 1
`,
	// curl serves the code-server installer as a no-op script, and AWS's
	// install script (requested with -o) as one that records its run and
	// reinstalls the official CLI stub.
	"curl": `#!/bin/bash
echo "curl $*" >> "$NAKAMA_STUB_LOG"
out=""
while [ $# -gt 0 ]; do case "$1" in -o) out="$2"; shift 2 ;; *) shift ;; esac; done
if [ -z "$out" ]; then echo 'echo "code-server installed"'; exit 0; fi
[ "${NAKAMA_STUB_FAIL:-}" = "awscli install" ] && { echo "curl: (22) 503" >&2; exit 22; }
cat > "$out" <<'INSTALLER'
echo "awscli installer $* XDG_DATA_HOME=$XDG_DATA_HOME" >> "$NAKAMA_STUB_LOG"
echo "aws-cli/2.99.1 Python/3.13 Linux/6 exe/x86_64" > "$XDG_DATA_HOME/aws-cli/version"
INSTALLER
`,
	// systemctl answers `show -p MainPID` with the PID of the Kiro Crew
	// gateway the kirocrew stub started, or 0 (Issue #149).
	"systemctl": `#!/bin/bash
echo "systemctl $*" >> "$NAKAMA_STUB_LOG"
[ "$1" = show ] || exit 0
cat "$NAKAMA_STUB_STATE/service-pid" 2>/dev/null || echo 0
`,
	// sleep records the wait instead of waiting.
	"sleep": `#!/bin/bash
echo "sleep $*" >> "$NAKAMA_STUB_LOG"
`,
	// sudo -u ubuntu [-H] <cmd...> runs as the current user with the fake
	// ubuntu home; anything else is refused.
	"sudo": `#!/bin/bash
[ "$1" = -u ] && [ "$2" = ubuntu ] || { echo "stub sudo: unexpected $*" >&2; exit 64; }
shift 2
[ "${1:-}" = -H ] && shift
export HOME="$NAKAMA_STUB_HOME"
exec "$@"
`,
	"code-server": `#!/bin/bash
echo "4.200.0 abc with Code 1.200.0"
`,
	// gpg is present on instances created after Issue #101.
	"gpg": `#!/bin/bash
exit 0
`,
	"chown": `#!/bin/bash
echo "chown $*" >> "$NAKAMA_STUB_LOG"
`,
	"aws": `#!/bin/bash
echo "aws $*" >> "$NAKAMA_STUB_LOG"
`,
}

type updateRun struct {
	stdout, stderr string
	exitErr        error
	log            string   // the update log on the "instance"
	calls          []string // what the stubs saw, in order
	home           string   // the fake ubuntu home
}

func (r updateRun) called(prefix string) bool {
	for _, c := range r.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// runUpdateScript runs script with the stubs first on PATH. The fixed
// paths of the instance (the log, the reboot flag, /home/ubuntu) are
// redirected into a temporary directory; prepare may add files there.
func runUpdateScript(t *testing.T, script string, env []string, prepare func(home string)) updateRun {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the update script runs on the Linux instance")
	}
	for _, tool := range []string{"bash", "head", "tr", "tail", "awk", "date", "seq", "cat", "find", "mkdir", "timeout"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "stubs")
	home := filepath.Join(dir, "home", "ubuntu")
	for _, d := range []string{bin, home, filepath.Join(dir, "proc"), filepath.Join(dir, "state")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range updateStubs {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if prepare != nil {
		prepare(home)
	}
	logPath := filepath.Join(dir, "update.log")
	rebootFlag := filepath.Join(dir, "reboot-required")
	if strings.Contains(strings.Join(env, " "), "NAKAMA_TEST_REBOOT=1") {
		if err := os.WriteFile(rebootFlag, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	callLog := filepath.Join(dir, "calls.log")

	// One pass, so a temporary directory under /home/ubuntu/ is not
	// redirected a second time. /proc, which the Kiro Crew gateway check
	// reads, goes to an empty directory unless prepare fills it, so the
	// AppArmor settings of the host never matter.
	s := strings.NewReplacer(
		updateLogPath, logPath,
		"/var/run/reboot-required", rebootFlag,
		"/home/ubuntu/", home+"/",
		"/proc/", filepath.Join(dir, "proc")+"/",
	).Replace(script)
	cmd := exec.Command("bash", "-c", s)
	cmd.Env = append(append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"NAKAMA_STUB_LOG="+callLog,
		"NAKAMA_STUB_HOME="+home,
		"NAKAMA_STUB_PROC="+filepath.Join(dir, "proc"),
		"NAKAMA_STUB_STATE="+filepath.Join(dir, "state"),
		"NAKAMA_STUB_PID=4242",
		"LC_ALL=C",
	), env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	r := updateRun{stdout: stdout.String(), stderr: stderr.String(), exitErr: err, home: home}
	if b, rerr := os.ReadFile(logPath); rerr == nil {
		r.log = string(b)
	}
	if b, rerr := os.ReadFile(callLog); rerr == nil {
		r.calls = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	return r
}

// ssmStdoutLimit is how much of a command's stdout GetCommandInvocation
// returns (StandardOutputContent: "The first 24,000 characters").
const ssmStdoutLimit = 24000

// ssmStdout is what the caller gets back of stdout.
func ssmStdout(s string) string {
	if len(s) > ssmStdoutLimit {
		return s[:ssmStdoutLimit]
	}
	return s
}

func bothUpdateScripts() map[string]string {
	return map[string]string{
		"code-server": buildUpdateScript("ap-northeast-1", "dev01", "/nakama/dev01/meta/code-server-version"),
		"bare":        buildBareUpdateScript(),
	}
}

// TestUpdateScriptKeepsTheMarkersWithinTheStdoutLimit: SSM returns only
// the first 24,000 characters of stdout, so the reboot marker must not
// depend on how much apt prints.
func TestUpdateScriptKeepsTheMarkersWithinTheStdoutLimit(t *testing.T) {
	for name, script := range bothUpdateScripts() {
		t.Run(name, func(t *testing.T) {
			r := runUpdateScript(t, script, []string{"NAKAMA_STUB_NOISE=60000", "NAKAMA_TEST_REBOOT=1"}, nil)
			if r.exitErr != nil {
				t.Fatalf("update failed: %v\nstderr: %s", r.exitErr, r.stderr)
			}
			if !rebootRequired(ssmStdout(r.stdout)) {
				t.Errorf("the reboot marker is not within the first %d characters of stdout (%d bytes): a required reboot would be missed", ssmStdoutLimit, len(r.stdout))
			}
			for _, line := range strings.Split(strings.TrimSpace(r.stdout), "\n") {
				if !strings.HasPrefix(line, "NAKAMA_") {
					t.Errorf("stdout carries more than result markers: %q", line)
				}
			}
			if len(r.stdout) > 1000 {
				t.Errorf("stdout is %d bytes; only the markers belong there", len(r.stdout))
			}
			if !strings.Contains(r.log, "apt-get dist-upgrade done") || len(r.log) < 60000 || !strings.Contains(r.log, "=== nakama update ") {
				t.Errorf("the full output must be in the log (%d bytes)", len(r.log))
			}
			if !strings.Contains(r.log, "+ apt-get update") {
				t.Errorf("the log should carry the xtrace of the script")
			}
		})
	}
}

func TestUpdateScriptReportsNoReboot(t *testing.T) {
	for name, script := range bothUpdateScripts() {
		r := runUpdateScript(t, script, nil, nil)
		if r.exitErr != nil || rebootRequired(r.stdout) || !strings.Contains(r.stdout, "NAKAMA_REBOOT_REQUIRED=0") {
			t.Errorf("%s: exit %v, stdout %q; want success with NAKAMA_REBOOT_REQUIRED=0", name, r.exitErr, r.stdout)
		}
	}
}

// TestUpdateScriptFailureShowsTheEndOfTheLog: a failure stops the script
// and puts the end of the log on stderr, small enough for the caller's
// 4,000-character error excerpt.
func TestUpdateScriptFailureShowsTheEndOfTheLog(t *testing.T) {
	for name, script := range bothUpdateScripts() {
		t.Run(name, func(t *testing.T) {
			r := runUpdateScript(t, script, []string{"NAKAMA_STUB_FAIL=apt-get dist-upgrade", "NAKAMA_STUB_NOISE=60000"}, nil)
			if r.exitErr == nil {
				t.Fatal("a failed apt-get must fail the update")
			}
			if strings.Contains(r.stdout, "NAKAMA_REBOOT_REQUIRED") {
				t.Errorf("no result marker after a failure: %q", r.stdout)
			}
			if !strings.Contains(r.stderr, "the update failed (exit 100)") || !strings.Contains(r.stderr, "E: stub apt-get dist-upgrade failed") {
				t.Errorf("stderr should name the failure and end with the log:\n%s", r.stderr)
			}
			if len(r.stderr) > 3900 {
				t.Errorf("stderr is %d bytes; the caller shows only the first 4,000", len(r.stderr))
			}
			if r.called("systemctl restart code-server") {
				t.Errorf("nothing may run after the failure: %q", r.calls)
			}
		})
	}
}

// officialAWSCLI installs a stand-in for the official AWS CLI in the fake
// ubuntu home, as on an instance created after Issue #101. It prints the
// version the (stub) installer last wrote and records its calls.
func officialAWSCLI(t *testing.T) func(home string) {
	return func(home string) {
		t.Helper()
		bin := filepath.Join(home, ".local", "aws-cli", "v2", "current", "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(home, ".local", "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		// nakama_aws clears the environment (env -i), so the stub carries
		// the call log path itself (runUpdateScript puts it two levels up).
		callLog := filepath.Join(filepath.Dir(filepath.Dir(home)), "calls.log")
		body := "#!/bin/bash\necho \"official-aws $* HOME=$HOME\" >> \"" + callLog + "\"\n" +
			"if [ \"$1\" = --version ]; then cat \"" + filepath.Join(home, ".local", "aws-cli", "version") + "\" 2>/dev/null || echo \"aws-cli/2.98.0 Python/3.13\"; fi\n"
		if err := os.WriteFile(filepath.Join(bin, "aws"), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(bin, "aws"), filepath.Join(home, ".local", "bin", "aws")); err != nil {
			t.Fatal(err)
		}
	}
}

// kiroCrew installs a stand-in kirocrew in the fake ubuntu home. Like
// the real one, restart prints a dashboard URL with an access token; so
// does service install here, in case a version starts to. service
// install behaves like Kiro Crew 0.14.3 (Issue #149): it starts the
// gateway (as NAKAMA_STUB_PID, unless NAKAMA_STUB_GATEWAY=down) and
// exits 0 even when it skips the AppArmor profile because ~/.kiro is
// group-writable. The gateway's label goes to the fake /proc:
// "kirocrew-userns (unconfined)", "unconfined" after a skipped profile,
// or NAKAMA_STUB_LABEL.
func kiroCrew(t *testing.T, failOn string) func(home string) {
	return func(home string) {
		t.Helper()
		bin := filepath.Join(home, ".local", "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		body := `#!/bin/bash
echo "kirocrew $* HOME=$HOME" >> "$NAKAMA_STUB_LOG"
[ "$1" = "` + failOn + `" ] && { echo "kirocrew $1: failed" >&2; exit 1; }
[ "$1" = restart ] && printf '\xe2\x9c\x85 Restarted kirocrew service.\n\xf0\x9f\x94\x91 http://kirocrew.localhost:5476?token=SECRET-TOKEN-123\n'
if [ "$1" = service ] && [ "$2" = install ]; then
  printf 'kirocrew service installed and started.\n   Open: http://kirocrew.localhost:5476?token=SECRET-TOKEN-123\n'
  label="kirocrew-userns (unconfined)"
  if [ -d "$HOME/.kiro" ] && [ -n "$(find "$HOME/.kiro" -perm /022 -print -quit)" ]; then
    echo "   Warning: AppArmor profile not installed: $HOME/.kiro is group-writable"
    label=unconfined
  fi
  [ -z "${NAKAMA_STUB_LABEL:-}" ] || label="$NAKAMA_STUB_LABEL"
  [ "${NAKAMA_STUB_GATEWAY:-}" != down ] || exit 0
  mkdir -p "$NAKAMA_STUB_PROC/$NAKAMA_STUB_PID/attr/apparmor"
  printf '%s\n' "$label" > "$NAKAMA_STUB_PROC/$NAKAMA_STUB_PID/attr/apparmor/current"
  echo "$NAKAMA_STUB_PID" > "$NAKAMA_STUB_STATE/service-pid"
fi
exit 0
`
		if err := os.WriteFile(filepath.Join(bin, "kirocrew"), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// kiroCLI installs a stand-in kiro-cli in the fake ubuntu home (Issue
// #158). It records its calls. Like the real one (3.10.x), `update`
// needs no terminal, prints a long download progress line and moves the
// version from 3.10.1 to 3.10.2. failOn "update" makes the update fail;
// failOn "version" makes `--version` print nothing, and failOn
// "badversion" makes it print a value that is no version.
func kiroCLI(t *testing.T, failOn string) func(home string) {
	return func(home string) {
		t.Helper()
		bin := filepath.Join(home, ".local", "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		body := `#!/bin/bash
echo "kiro-cli $* HOME=$HOME" >> "$NAKAMA_STUB_LOG"
v="$(cat "$HOME/.local/kiro-cli-version" 2>/dev/null || echo 3.10.1)"
case "$1" in
  update)
    [ "` + failOn + `" = update ] && { echo "kiro-cli update: download failed" >&2; exit 1; }
    printf 'Checking for updates...\nUpdate available: %s -> 3.10.2\nDownloading installer...\n' "$v"
    for i in $(seq 0 100); do printf 'Downloading: %d%%' "$i"; done; echo
    echo "Successfully updated to version 3.10.2"
    echo 3.10.2 > "$HOME/.local/kiro-cli-version"
    exit 0 ;;
  --version)
    [ "` + failOn + `" = version ] && exit 0
    [ "` + failOn + `" = badversion ] && { echo "kiro-cli 3.1x"; exit 0; }
    echo "kiro-cli $v"
    exit 0 ;;
esac
echo "stub kiro-cli: unexpected $*" >&2
exit 64
`
		if err := os.WriteFile(filepath.Join(bin, "kiro-cli"), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// restrictedKernel sets kernel.apparmor_restrict_unprivileged_userns=1
// in the fake /proc of runUpdateScript, which sits two levels above the
// fake home (Issue #149).
func restrictedKernel(t *testing.T) func(home string) {
	return func(home string) {
		t.Helper()
		p := filepath.Join(filepath.Dir(filepath.Dir(home)), "proc", "sys", "kernel", "apparmor_restrict_unprivileged_userns")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// groupWritableKiro leaves a group-writable ~/.kiro tree, as an older
// Kiro Crew installer did under the umask 0002 of ubuntu.
func groupWritableKiro(t *testing.T) func(home string) {
	return func(home string) {
		t.Helper()
		bin := filepath.Join(home, ".kiro", "crew-venv", "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{filepath.Join(home, ".kiro"), filepath.Join(home, ".kiro", "crew-venv"), bin} {
			if err := os.Chmod(d, 0o775); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func both(fns ...func(string)) func(string) {
	return func(home string) {
		for _, f := range fns {
			f(home)
		}
	}
}

// TestUpdateScriptUpdatesTheAWSCLIAndKiroCrew covers an instance created
// after Issue #101, with Kiro Crew.
func TestUpdateScriptUpdatesTheAWSCLIAndKiroCrew(t *testing.T) {
	for name, script := range bothUpdateScripts() {
		t.Run(name, func(t *testing.T) {
			r := runUpdateScript(t, script, nil, both(officialAWSCLI(t), kiroCrew(t, "")))
			if r.exitErr != nil {
				t.Fatalf("update failed: %v\nstderr: %s\nlog: %s", r.exitErr, r.stderr, r.log)
			}
			if !r.called("awscli installer --quiet XDG_DATA_HOME=" + r.home + "/.local") {
				t.Errorf("the AWS CLI must be updated in ~/.local/aws-cli; calls %q", r.calls)
			}
			if got := updateMarker(r.stdout, "NAKAMA_AWSCLI"); got != "2.99.1" {
				t.Errorf("NAKAMA_AWSCLI = %q, want the version after the update (2.99.1); stdout %q", got, r.stdout)
			}
			// kirocrew update, then service install (Issue #147), both as
			// ubuntu, in that order.
			var kc []string
			for _, c := range r.calls {
				if strings.HasPrefix(c, "kirocrew ") {
					kc = append(kc, c)
				}
			}
			if len(kc) != 2 || !strings.HasPrefix(kc[0], "kirocrew update HOME="+r.home) || !strings.HasPrefix(kc[1], "kirocrew service install HOME="+r.home) {
				t.Errorf("want kirocrew update then kirocrew service install as ubuntu; got %q", kc)
			}
			if updateMarker(r.stdout, "NAKAMA_KIROCREW") != KiroCrewUpdated {
				t.Errorf("stdout %q lacks NAKAMA_KIROCREW=updated", r.stdout)
			}
			// restart prints a dashboard token; it must not reach the log
			// (or SSM's output, which a failure would show).
			if strings.Contains(r.log+r.stdout+r.stderr, "SECRET-TOKEN-123") {
				t.Errorf("the Kiro Crew access token leaked into the update output")
			}
			if !strings.Contains(r.log, "Kiro Crew updated and restarted") {
				t.Errorf("the log should say Kiro Crew was updated")
			}
		})
	}
}

// TestUpdateScriptLeavesOlderInstancesAlone: an instance from before
// Issue #101 keeps its snap AWS CLI (no official install is added), and
// one created with --no-kiro has no Kiro Crew to update.
func TestUpdateScriptLeavesOlderInstancesAlone(t *testing.T) {
	for name, script := range bothUpdateScripts() {
		t.Run(name, func(t *testing.T) {
			r := runUpdateScript(t, script, nil, nil)
			if r.exitErr != nil {
				t.Fatalf("update failed: %v\nstderr: %s", r.exitErr, r.stderr)
			}
			if r.called("awscli installer") || r.called("curl -fsSL https://awscli.amazonaws.com") {
				t.Errorf("no official AWS CLI may be installed on an older instance; calls %q", r.calls)
			}
			if _, err := os.Stat(filepath.Join(r.home, ".local", "bin", "aws")); err == nil {
				t.Errorf("~/.local/bin/aws appeared")
			}
			if r.called("kirocrew") || r.called("kiro-cli") || strings.Contains(r.stdout, "NAKAMA_KIROCREW") ||
				strings.Contains(r.stdout, "NAKAMA_KIROCLI") || strings.Contains(r.stdout, "NAKAMA_AWSCLI") {
				t.Errorf("nothing to report without the tools: calls %q, stdout %q", r.calls, r.stdout)
			}
			if !strings.Contains(r.stdout, "NAKAMA_REBOOT_REQUIRED=0") {
				t.Errorf("the update must still finish: %q", r.stdout)
			}
		})
	}
}

// TestUpdateScriptKiroCrewFailureOnlyWarns: the OS and code-server are
// updated by then, so a failing kirocrew does not fail the update.
func TestUpdateScriptKiroCrewFailureOnlyWarns(t *testing.T) {
	for _, failOn := range []string{"update", "service"} {
		r := runUpdateScript(t, buildUpdateScript("ap-northeast-1", "dev01", "/v"), nil, kiroCrew(t, failOn))
		if r.exitErr != nil {
			t.Fatalf("kirocrew %s failing must not fail the update: %v\n%s", failOn, r.exitErr, r.stderr)
		}
		if updateMarker(r.stdout, "NAKAMA_KIROCREW") != KiroCrewFailed || !strings.Contains(r.stdout, "NAKAMA_REBOOT_REQUIRED=0") {
			t.Errorf("kirocrew %s: stdout %q, want NAKAMA_KIROCREW=failed and the reboot marker", failOn, r.stdout)
		}
		if failOn == "update" && r.called("kirocrew service") {
			t.Errorf("service install must not run after a failed update; calls %q", r.calls)
		}
		if !strings.Contains(r.log, "WARNING kirocrew update or kirocrew service install failed") {
			t.Errorf("the log should carry the warning")
		}
	}
}

// TestUpdateScriptAWSCLIFailureFailsTheUpdate: as with code-server, a
// failed AWS CLI update fails the command.
func TestUpdateScriptAWSCLIFailureFailsTheUpdate(t *testing.T) {
	r := runUpdateScript(t, buildUpdateScript("ap-northeast-1", "dev01", "/v"), []string{"NAKAMA_STUB_FAIL=awscli install"},
		both(officialAWSCLI(t), kiroCrew(t, "")))
	if r.exitErr == nil {
		t.Fatal("a failed AWS CLI update must fail the update")
	}
	if !strings.Contains(r.stderr, "curl: (22)") || strings.Contains(r.stdout, "NAKAMA_REBOOT_REQUIRED") {
		t.Errorf("stderr %q / stdout %q", r.stderr, r.stdout)
	}
}

// TestUpdateScriptRecordsTheVersionThroughNakamaAWS: on an instance with
// the official CLI, the code-server version is written by running it as
// ubuntu with ubuntu's AWS settings ignored, not as root.
func TestUpdateScriptRecordsTheVersionThroughNakamaAWS(t *testing.T) {
	r := runUpdateScript(t, buildUpdateScript("ap-northeast-1", "dev01", "/nakama/dev01/meta/code-server-version"), nil, officialAWSCLI(t))
	if r.exitErr != nil {
		t.Fatalf("update failed: %v\n%s", r.exitErr, r.stderr)
	}
	want := "official-aws ssm put-parameter --region ap-northeast-1 --name /nakama/dev01/meta/code-server-version --type String --overwrite --value 4.200.0 HOME=/nonexistent"
	if !r.called(want) {
		t.Errorf("want %q; calls %q", want, r.calls)
	}
	if r.called("aws ssm put-parameter") {
		t.Errorf("root's aws (the snap link) must not be used when the official CLI is there; calls %q", r.calls)
	}
}

// TestUpdateScriptSetsTheCookieSuffix runs the update against a fake
// code-server config (Issue #118): a supported code-server gets
// cookie-suffix set to the instance name, once; a user's own value and
// an older code-server are left alone.
func TestUpdateScriptSetsTheCookieSuffix(t *testing.T) {
	const cfgRel = ".config/code-server/config.yaml"
	writeCfg := func(content string) func(home string) {
		return func(home string) {
			p := filepath.Join(home, cfgRel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	readCfg := func(r updateRun) string {
		b, err := os.ReadFile(filepath.Join(r.home, cfgRel))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	script := buildUpdateScript("ap-northeast-1", "dev01", "/v")
	base := "bind-addr: 0.0.0.0:8080\nauth: password\npassword: secret\ncert: false\n"

	t.Run("supported", func(t *testing.T) {
		r := runUpdateScript(t, script, nil, writeCfg(base))
		if r.exitErr != nil {
			t.Fatalf("update failed: %v\n%s", r.exitErr, r.stderr)
		}
		if got := readCfg(r); got != base+"cookie-suffix: dev01\n" {
			t.Errorf("config = %q", got)
		}
		if !strings.Contains(r.log, "set cookie-suffix to dev01") {
			t.Errorf("the log should say what was set")
		}
		if strings.Contains(r.stdout, "cookie-suffix") {
			t.Errorf("stdout carries more than result markers: %q", r.stdout)
		}
	})
	t.Run("already set", func(t *testing.T) {
		own := base + "cookie-suffix: mine\n"
		r := runUpdateScript(t, script, nil, writeCfg(own))
		if r.exitErr != nil {
			t.Fatalf("update failed: %v\n%s", r.exitErr, r.stderr)
		}
		if got := readCfg(r); got != own {
			t.Errorf("a cookie-suffix the user set must be kept; config = %q", got)
		}
	})
	t.Run("old code-server", func(t *testing.T) {
		old := func(home string) {
			writeCfg(base)(home)
			// Shadow the stub with a code-server that predates the option.
			bin := filepath.Join(filepath.Dir(filepath.Dir(home)), "stubs", "code-server")
			if err := os.WriteFile(bin, []byte("#!/bin/bash\necho \"4.106.3 abc with Code 1.106.3\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		r := runUpdateScript(t, script, nil, old)
		if r.exitErr != nil {
			t.Fatalf("update failed: %v\n%s", r.exitErr, r.stderr)
		}
		if got := readCfg(r); got != base {
			t.Errorf("code-server 4.106.3 does not know cookie-suffix (it would not start); config = %q", got)
		}
		if !strings.Contains(r.log, "needs 4.107.0 or later") {
			t.Errorf("the log should say why the suffix was skipped")
		}
	})
}

// kirocrewCalls are the kirocrew invocations of a run, in order.
func (r updateRun) kirocrewCalls() []string {
	var kc []string
	for _, c := range r.calls {
		if strings.HasPrefix(c, "kirocrew ") {
			kc = append(kc, c)
		}
	}
	return kc
}

// TestUpdateScriptReinstallsTheKiroCrewService covers Issue #147 on a
// kernel that restricts user namespaces (Issue #149): after kirocrew
// update, ~/.kiro is tightened and kirocrew service install attaches
// the profile again and restarts the gateway, which is then checked.
func TestUpdateScriptReinstallsTheKiroCrewService(t *testing.T) {
	for name, script := range bothUpdateScripts() {
		t.Run(name, func(t *testing.T) {
			r := runUpdateScript(t, script, nil, both(restrictedKernel(t), groupWritableKiro(t), kiroCrew(t, "")))
			if r.exitErr != nil {
				t.Fatalf("update failed: %v\nstderr: %s\nlog: %s", r.exitErr, r.stderr, r.log)
			}
			if got := updateMarker(r.stdout, "NAKAMA_KIROCREW"); got != KiroCrewUpdated {
				t.Errorf("NAKAMA_KIROCREW=%q, want %q (the chmod must come before service install); log:\n%s", got, KiroCrewUpdated, r.log)
			}
			kc := r.kirocrewCalls()
			if len(kc) != 2 || !strings.HasPrefix(kc[0], "kirocrew update ") || !strings.HasPrefix(kc[1], "kirocrew service install ") {
				t.Errorf("want kirocrew update, then kirocrew service install; got %q", kc)
			}
			if r.called("kirocrew restart") {
				t.Errorf("service install restarts the gateway; no separate restart: %q", kc)
			}
			if !r.called("systemctl show -p MainPID --value kirocrew.service") {
				t.Errorf("the gateway must be checked after service install; calls %q", r.calls)
			}
			fi, err := os.Stat(filepath.Join(r.home, ".kiro", "crew-venv", "bin"))
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm()&0o022 != 0 {
				t.Errorf("~/.kiro must be tightened before service install; ~/.kiro/crew-venv/bin is %v", fi.Mode().Perm())
			}
			if strings.Contains(r.log+r.stdout+r.stderr, "SECRET-TOKEN-123") || strings.Contains(r.log, "Warning: AppArmor") {
				t.Errorf("the kirocrew output must be discarded, not logged:\n%s", r.log)
			}
		})
	}
}

// TestUpdateScriptReportsAnUnconfinedKiroCrewGateway: a gateway that
// runs without its profile is reported as unconfined, with the cause and
// the fix in the log, and the update itself succeeds. The extra marker
// stays within the part of stdout SSM returns, next to a long apt run.
func TestUpdateScriptReportsAnUnconfinedKiroCrewGateway(t *testing.T) {
	for name, script := range bothUpdateScripts() {
		t.Run(name, func(t *testing.T) {
			env := []string{"NAKAMA_STUB_LABEL=unconfined", "NAKAMA_STUB_NOISE=60000", "NAKAMA_TEST_REBOOT=1"}
			r := runUpdateScript(t, script, env, both(restrictedKernel(t), kiroCrew(t, "")))
			if r.exitErr != nil {
				t.Fatalf("an unconfined gateway must not fail the update: %v\nstderr: %s", r.exitErr, r.stderr)
			}
			got := ssmStdout(r.stdout)
			if updateMarker(got, "NAKAMA_KIROCREW") != KiroCrewUnconfined || !rebootRequired(got) {
				t.Errorf("want NAKAMA_KIROCREW=unconfined and the reboot marker in the returned stdout, got %q", got)
			}
			for _, line := range strings.Split(strings.TrimSpace(r.stdout), "\n") {
				if !strings.HasPrefix(line, "NAKAMA_") {
					t.Errorf("stdout carries more than result markers: %q", line)
				}
			}
			for _, w := range []string{
				"runs without the kirocrew-userns AppArmor profile (label: unconfined)",
				"chmod -R go-w ~/.kiro && kirocrew service install",
				"WARNING Kiro Crew was updated, but its gateway cannot start agents",
			} {
				if !strings.Contains(r.log, w) {
					t.Errorf("the log lacks %q", w)
				}
			}
			if strings.Contains(r.log+r.stdout+r.stderr, "SECRET-TOKEN-123") {
				t.Errorf("the Kiro Crew access token leaked into the update output")
			}
		})
	}
}

// TestUpdateScriptReportsAKiroCrewGatewayThatDoesNotStart: service
// install succeeded but no gateway process appears; that is a failed
// Kiro Crew update.
func TestUpdateScriptReportsAKiroCrewGatewayThatDoesNotStart(t *testing.T) {
	r := runUpdateScript(t, buildUpdateScript("ap-northeast-1", "dev01", "/v"), []string{"NAKAMA_STUB_GATEWAY=down"},
		both(restrictedKernel(t), kiroCrew(t, "")))
	if r.exitErr != nil {
		t.Fatalf("update failed: %v\n%s", r.exitErr, r.stderr)
	}
	if got := updateMarker(r.stdout, "NAKAMA_KIROCREW"); got != KiroCrewFailed {
		t.Errorf("NAKAMA_KIROCREW=%q, want %q", got, KiroCrewFailed)
	}
	if !strings.Contains(r.log, "the Kiro Crew gateway (kirocrew.service) is not running") {
		t.Errorf("the log should say the gateway is not running:\n%s", r.log)
	}
}

// TestUpdateScriptSkipsTheKiroCrewCheckWithoutTheRestriction: without
// the user namespace restriction the gateway needs no profile, so the
// label is not read and systemd is not asked.
func TestUpdateScriptSkipsTheKiroCrewCheckWithoutTheRestriction(t *testing.T) {
	r := runUpdateScript(t, buildUpdateScript("ap-northeast-1", "dev01", "/v"), []string{"NAKAMA_STUB_LABEL=unconfined"}, kiroCrew(t, ""))
	if r.exitErr != nil {
		t.Fatalf("update failed: %v\n%s", r.exitErr, r.stderr)
	}
	if got := updateMarker(r.stdout, "NAKAMA_KIROCREW"); got != KiroCrewUpdated {
		t.Errorf("NAKAMA_KIROCREW=%q, want %q", got, KiroCrewUpdated)
	}
	if r.called("systemctl show") {
		t.Errorf("no check expected without the restriction; calls %q", r.calls)
	}
}

// indexOfCall is the position of the first recorded call starting with
// prefix, or -1.
func (r updateRun) indexOfCall(prefix string) int {
	for i, c := range r.calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

// TestUpdateScriptUpdatesKiroCLI covers Issue #158: `kiro-cli update`
// runs as ubuntu before Kiro Crew is updated, its progress output stays
// out of the log, and the version afterwards reaches the caller.
func TestUpdateScriptUpdatesKiroCLI(t *testing.T) {
	for name, script := range bothUpdateScripts() {
		t.Run(name, func(t *testing.T) {
			r := runUpdateScript(t, script, nil, both(kiroCLI(t, ""), kiroCrew(t, "")))
			if r.exitErr != nil {
				t.Fatalf("update failed: %v\nstderr: %s\nlog: %s", r.exitErr, r.stderr, r.log)
			}
			if got := updateMarker(r.stdout, "NAKAMA_KIROCLI"); got != "3.10.2" {
				t.Errorf("NAKAMA_KIROCLI=%q, want the version after the update (3.10.2); stdout %q", got, r.stdout)
			}
			update, crew := r.indexOfCall("kiro-cli update HOME="+r.home), r.indexOfCall("kirocrew update")
			if update < 0 || crew < 0 || update > crew {
				t.Errorf("want kiro-cli update as ubuntu before kirocrew update; calls %q", r.calls)
			}
			if !r.called("kiro-cli --version HOME=" + r.home) {
				t.Errorf("the version must be read as ubuntu after the update; calls %q", r.calls)
			}
			if strings.Contains(r.log, "Downloading:") || !strings.Contains(r.log, "nakama: Kiro CLI updated (3.10.2)") {
				t.Errorf("the log should say Kiro CLI was updated, without its progress output:\n%s", r.log)
			}
			for _, line := range strings.Split(strings.TrimSpace(r.stdout), "\n") {
				if !strings.HasPrefix(line, "NAKAMA_") {
					t.Errorf("stdout carries more than result markers: %q", line)
				}
			}
		})
	}
}

// TestUpdateScriptKiroCLIFailureOnlyWarns: a failed `kiro-cli update`,
// no version afterwards, or a value that is no version reaches the
// caller as a failed Kiro CLI update, and neither the update nor the
// Kiro Crew step after it stops.
func TestUpdateScriptKiroCLIFailureOnlyWarns(t *testing.T) {
	for _, failOn := range []string{"update", "version", "badversion"} {
		t.Run(failOn, func(t *testing.T) {
			r := runUpdateScript(t, buildUpdateScript("ap-northeast-1", "dev01", "/v"), nil, both(kiroCLI(t, failOn), kiroCrew(t, "")))
			if r.exitErr != nil {
				t.Fatalf("a failing kiro-cli must not fail the update: %v\n%s", r.exitErr, r.stderr)
			}
			var res UpdateResult
			applyToolMarkers(&res, r.stdout)
			if !res.KiroCLIUpdateFailed || res.KiroCLIVersion != "" {
				t.Errorf("want a failed Kiro CLI update and no version; got %+v from stdout %q", res, r.stdout)
			}
			if failOn == "badversion" {
				return // the script itself took 3.1x for a version; only the caller can tell
			}
			if got := updateMarker(r.stdout, "NAKAMA_KIROCLI"); got != "failed" {
				t.Errorf("NAKAMA_KIROCLI=%q, want failed; stdout %q", got, r.stdout)
			}
			if updateMarker(r.stdout, "NAKAMA_KIROCREW") != KiroCrewUpdated || !strings.Contains(r.stdout, "NAKAMA_REBOOT_REQUIRED=0") {
				t.Errorf("Kiro Crew and the rest of the update must still run; stdout %q", r.stdout)
			}
			if !strings.Contains(r.log, "WARNING kiro-cli update failed") {
				t.Errorf("the log should carry the warning:\n%s", r.log)
			}
		})
	}
}
