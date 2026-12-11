package kiro

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The tests in this file execute the install fragment with bash against
// stub commands, rather than only checking that certain strings appear
// in it. Issue #79 was a string that looked right to such checks
// (`kiro-cli crew -y install`) and failed on every real instance, and
// the re-run of the install after Issue #149 failed on a live instance
// because the Kiro CLI installer refused to replace kiro-cli. The stubs
// reproduce what the real commands do with their arguments and with an
// existing install, so a wrong command line fails here instead.

// stubKiroCLI is the kiro-cli the stub installer puts in ~/.local/bin.
// The install does not run it (since Issue #156 Kiro Crew comes from its
// own installer), so every call is recorded for the tests to see.
const stubKiroCLI = `#!/bin/bash
echo "kiro-cli $*" >> "$NAKAMA_STUB_LOG"
[ "$1" = --version ] && echo "kiro-cli 3.10.1"
exit 0
`

// stubKirocrew accepts the subcommands Kiro Crew has and rejects the
// rest with argparse's exit status 2, as the real CLI does.
//
// `service install` behaves like Kiro Crew 0.14.3 (Issue #149): it
// installs and starts the gateway service, and when a directory under
// ~/.kiro is group- or world-writable it skips the AppArmor profile with
// a "Warning:" line and still exits 0. The gateway it starts gets the
// kernel label that outcome produces: "kirocrew-userns (unconfined)"
// (the profile's flags=(unconfined)) or "unconfined". It is written
// under the fake /proc for the PID systemctl reports (see stubSystemctl).
// NAKAMA_STUB_LABEL overrides the label (e.g. a host without
// apparmor_parser, where Kiro Crew says the profile is "not needed"),
// NAKAMA_STUB_ATTR=legacy writes it to attr/current only, NUL-terminated,
// as kernels without the per-LSM attr/apparmor directory expose it, and
// NAKAMA_STUB_GATEWAY=down leaves the service without a running process.
const stubKirocrew = `#!/bin/bash
echo "kirocrew $*" >> "$NAKAMA_STUB_LOG"
case "$1" in
  --version) echo "kirocrew 0.14.3"; exit 0 ;;
  service)
    [ "$2" = install ] || { echo "kirocrew service: invalid choice: '$2'" >&2; exit 2; }
    echo "kirocrew service installed and started."
    label="kirocrew-userns (unconfined)"
    if [ -n "$(find "$HOME/.kiro" -perm /022 -print -quit)" ]; then
      echo "   Warning: AppArmor profile not installed: $HOME/.kiro is group- or world-writable"
      label=unconfined
      echo "service installed, profile skipped" >> "$NAKAMA_STUB_LOG"
    else
      echo "service installed, profile attached" >> "$NAKAMA_STUB_LOG"
    fi
    [ -z "${NAKAMA_STUB_LABEL:-}" ] || label="$NAKAMA_STUB_LABEL"
    [ "${NAKAMA_STUB_GATEWAY:-}" != down ] || exit 0
    attr="$NAKAMA_STUB_PROC/$NAKAMA_STUB_PID/attr"
    if [ "${NAKAMA_STUB_ATTR:-}" = legacy ]; then
      mkdir -p "$attr" && printf '%s\n\0' "$label" > "$attr/current"
    else
      mkdir -p "$attr/apparmor" && printf '%s\n' "$label" > "$attr/apparmor/current"
    fi
    echo "$NAKAMA_STUB_PID" > "$NAKAMA_STUB_STATE/service-pid"
    exit 0 ;;
  gateway|doctor|status|restart|stop|logs|token|update|setup|config) exit 0 ;;
  *) echo "kirocrew: error: argument <command>: invalid choice: '$1'" >&2; exit 2 ;;
esac
`

// stubSystemctl answers `systemctl show -p MainPID --value
// kirocrew.service` the way systemd does: the PID of the running
// gateway, or 0 when there is none. NAKAMA_STUB_STATE/mainpid-queue may
// hold answers for the first calls, one per line, to model a service
// that is still starting.
const stubSystemctl = `#!/bin/bash
echo "systemctl $*" >> "$NAKAMA_STUB_LOG"
[ "$1" = show ] || exit 0
n=$(( $(cat "$NAKAMA_STUB_STATE/show-calls" 2>/dev/null || echo 0) + 1 ))
echo "$n" > "$NAKAMA_STUB_STATE/show-calls"
queued="$(sed -n "${n}p" "$NAKAMA_STUB_STATE/mainpid-queue" 2>/dev/null)"
if [ -n "$queued" ]; then echo "$queued"; exit 0; fi
cat "$NAKAMA_STUB_STATE/service-pid" 2>/dev/null || echo 0
`

// stubSleep records the wait instead of waiting.
const stubSleep = `#!/bin/bash
echo "sleep $*" >> "$NAKAMA_STUB_LOG"
`

// stubCurl serves the two official installers the install pipes to a
// shell. A URL containing NAKAMA_STUB_CURL_FAIL fails as an HTTP error
// does under -f (exit 22, nothing on stdout).
//
//   - https://cli.kiro.dev/install places the kiro-cli stub in
//     ~/.local/bin. Like the real one (kiro-cli 3.10.1's installer), it
//     refuses to replace an existing kiro-cli without a terminal unless
//     it gets --force, as it did on a live instance when `provision
//     --preset kiro` ran again.
//   - https://download.crew.kiro.dev/cli.sh (Issue #156) is POSIX sh, as
//     the real one is, and records the shell it runs under. Like the real
//     one (2026-12), it masks group/other write in its umask, places the
//     kirocrew stub in ~/.kiro/crew-venv with a ~/.local/bin/kirocrew
//     link, installs over an existing install, and neither edits shell rc
//     files nor installs the service. NAKAMA_STUB_CREW_EXIT makes it end
//     with that status after installing, as the real one ends with 3 on a
//     first install where its default engine cannot run.
const stubCurl = `#!/bin/bash
echo "curl $*" >> "$NAKAMA_STUB_LOG"
case "$*" in
  *"${NAKAMA_STUB_CURL_FAIL:-no-url-fails}"*)
    echo "curl: (22) The requested URL returned error: 503" >&2
    exit 22 ;;
esac
case "$*" in
  *https://cli.kiro.dev/install*)
    cat <<'INSTALLER'
echo "kiro-cli installer $*" >> "$NAKAMA_STUB_LOG"
force=0
for a in "$@"; do case "$a" in --force|-f) force=1 ;; esac; done
if [ -e "$HOME/.local/bin/kiro-cli" ] && [ "$force" != 1 ]; then
  echo "Existing Kiro CLI installation found at $HOME/.local/bin/kiro-cli"
  echo "No terminal to confirm replacing the existing Kiro CLI installation. Re-run with --force to replace it." >&2
  exit 1
fi
mkdir -p "$HOME/.local/bin"
cp "$NAKAMA_STUB_KIROCLI" "$HOME/.local/bin/kiro-cli"
chmod 0755 "$HOME/.local/bin/kiro-cli"
echo "Installation complete!"
INSTALLER
    ;;
  *https://download.crew.kiro.dev/cli.sh*)
    cat <<'CREWINSTALLER'
echo "kirocrew installer ran under $0" >> "$NAKAMA_STUB_LOG"
umask 022
how=fresh
[ -x "$HOME/.kiro/crew-venv/bin/kirocrew" ] && how="over an existing install"
mkdir -p "$HOME/.kiro/crew-venv/bin" "$HOME/.local/bin"
cp "$NAKAMA_STUB_KIROCREW" "$HOME/.kiro/crew-venv/bin/kirocrew"
chmod 0755 "$HOME/.kiro/crew-venv/bin/kirocrew"
ln -sf "$HOME/.kiro/crew-venv/bin/kirocrew" "$HOME/.local/bin/kirocrew"
echo "kirocrew installed ($how)" >> "$NAKAMA_STUB_LOG"
if [ -n "${NAKAMA_STUB_CREW_EXIT:-}" ]; then
  echo "kirocrew-install: this host cannot run the default engine" >&2
  exit "$NAKAMA_STUB_CREW_EXIT"
fi
echo "Kiro Crew installed."
CREWINSTALLER
    ;;
  *) echo "stub curl: unexpected $*" >&2; exit 64 ;;
esac
`

// stubSudo runs `sudo -u ubuntu -H <cmd...>` as the current user, with
// HOME pointing at the fake ubuntu home. Anything else is refused, so
// the script cannot drop to a user other than ubuntu unnoticed.
const stubSudo = `#!/bin/bash
[ "$1" = -u ] && [ "$2" = ubuntu ] && [ "$3" = -H ] || { echo "stub sudo: unexpected $*" >&2; exit 64; }
shift 3
export HOME="$NAKAMA_STUB_HOME"
exec "$@"
`

// stubChown accepts the one chown the script does (of the fake
// ~/.bashrc to ubuntu:ubuntu) without needing root.
const stubChown = `#!/bin/bash
echo "chown $*" >> "$NAKAMA_STUB_LOG"
`

type installRun struct {
	out  string   // combined stdout/stderr of the fragment
	log  []string // commands the stubs saw, in order
	home string   // the fake ubuntu home
}

// stubPID is the PID the stub gateway service runs as.
const stubPID = "4242"

// installHost is the instance the install harness models.
type installHost struct {
	// preinstalled creates a working Kiro CLI and Kiro Crew beforehand,
	// as on an instance where the script runs a second time
	// (`provision`).
	preinstalled bool
	// restrict is the content of
	// /proc/sys/kernel/apparmor_restrict_unprivileged_userns; "" leaves
	// the file out (a kernel without the restriction).
	restrict string
	// mainPIDQueue holds the first answers of `systemctl show -p
	// MainPID` (see stubSystemctl).
	mainPIDQueue []string
	// env is added to the environment of the fragment (NAKAMA_STUB_*).
	env []string
	// xtrace runs the fragment under `set -euxo pipefail`, as the
	// user-data does, instead of `set -euo pipefail`.
	xtrace bool
}

// runInstallScript executes script (the fragment, wrapped the way the
// user-data wraps it) with the stubs first on PATH, on a host without
// the user namespace restriction.
func runInstallScript(t *testing.T, script string, preinstalled bool) installRun {
	t.Helper()
	return runInstallScriptOn(t, script, installHost{preinstalled: preinstalled})
}

// runInstallScriptOn is runInstallScript on the given host.
func runInstallScriptOn(t *testing.T, script string, host installHost) installRun {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the install script runs on the Linux instance")
	}
	for _, tool := range []string{"bash", "find", "grep", "mkdir", "cp", "ln", "chmod", "cat", "sed", "tr"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	preinstalled := host.preinstalled
	dir := t.TempDir()
	bin := filepath.Join(dir, "stubs")
	home := filepath.Join(dir, "home", "ubuntu")
	stubs := filepath.Join(dir, "stub-src")
	proc := filepath.Join(dir, "proc")
	state := filepath.Join(dir, "state")
	for _, d := range []string{bin, home, stubs, proc, state} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(bin, "sudo"), stubSudo)
	write(filepath.Join(bin, "curl"), stubCurl)
	write(filepath.Join(bin, "chown"), stubChown)
	write(filepath.Join(bin, "systemctl"), stubSystemctl)
	write(filepath.Join(bin, "sleep"), stubSleep)
	if host.restrict != "" {
		sysctl := filepath.Join(proc, "sys", "kernel", "apparmor_restrict_unprivileged_userns")
		if err := os.MkdirAll(filepath.Dir(sysctl), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sysctl, []byte(host.restrict+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if len(host.mainPIDQueue) > 0 {
		q := strings.Join(host.mainPIDQueue, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(state, "mainpid-queue"), []byte(q), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(stubs, "kiro-cli"), stubKiroCLI)
	write(filepath.Join(stubs, "kirocrew"), stubKirocrew)
	if preinstalled {
		local := filepath.Join(home, ".local", "bin")
		venv := filepath.Join(home, ".kiro", "crew-venv", "bin")
		for _, d := range []string{local, venv} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		write(filepath.Join(local, "kiro-cli"), stubKiroCLI)
		write(filepath.Join(venv, "kirocrew"), stubKirocrew)
		if err := os.Symlink(filepath.Join(venv, "kirocrew"), filepath.Join(local, "kirocrew")); err != nil {
			t.Fatal(err)
		}
		// As on the instance: umask 0002 left the tree group-writable.
		if err := os.Chmod(filepath.Join(home, ".kiro"), 0o775); err != nil {
			t.Fatal(err)
		}
	}
	logPath := filepath.Join(dir, "calls.log")

	// The fragment hard-codes /home/ubuntu for ~/.bashrc and reads /proc
	// for the gateway check; point both into the test directory so the
	// test never touches the real file system or depends on the AppArmor
	// settings of the host (an empty fake /proc: no userns restriction).
	fragment := strings.NewReplacer(
		"/home/ubuntu/", home+"/",
		"/proc/", proc+"/",
	).Replace(script)
	opts := "set -euo pipefail\n"
	if host.xtrace {
		opts = "set -euxo pipefail\n"
	}
	wrapped := opts + fragment + "\necho nakama-fragment-returned\n"
	cmd := exec.Command("bash", "-c", wrapped)
	cmd.Env = append(append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"NAKAMA_STUB_LOG="+logPath,
		"NAKAMA_STUB_HOME="+home,
		"NAKAMA_STUB_KIROCLI="+filepath.Join(stubs, "kiro-cli"),
		"NAKAMA_STUB_KIROCREW="+filepath.Join(stubs, "kirocrew"),
		"NAKAMA_STUB_PROC="+proc,
		"NAKAMA_STUB_STATE="+state,
		"NAKAMA_STUB_PID="+stubPID,
		"LC_ALL=C",
	), host.env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the fragment must never abort its caller (it is best-effort): %v\n%s", err, out)
	}
	var calls []string
	if b, err := os.ReadFile(logPath); err == nil {
		calls = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	return installRun{out: string(out), log: calls, home: home}
}

func (r installRun) called(prefix string) bool {
	return r.count(prefix) > 0
}

// count is how many of the recorded calls start with prefix.
func (r installRun) count(prefix string) int {
	n := 0
	for _, c := range r.log {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// result is the value of the NAKAMA_KIRO line the fragment printed, or
// "" without one.
func (r installRun) result() string {
	for _, line := range strings.Split(r.out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), ResultMarker+"="); ok {
			return v
		}
	}
	return ""
}

func TestInstallScriptInstallsTheGatewayService(t *testing.T) {
	for _, tc := range []struct {
		name         string
		preinstalled bool
	}{
		{"fresh instance", false},
		{"re-run on an instance that already has Kiro Crew", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runInstallScript(t, InstallScript(), tc.preinstalled)
			if !r.called("service installed") {
				t.Fatalf("the gateway service was not installed\ncalls: %q\noutput:\n%s", r.log, r.out)
			}
			if strings.Contains(r.out, "WARNING") {
				t.Errorf("a successful install must not warn:\n%s", r.out)
			}
			if !strings.Contains(r.out, "nakama: Kiro CLI and Kiro Crew ready") {
				t.Errorf("the success message is missing:\n%s", r.out)
			}
			if got := r.result(); got != ResultReady {
				t.Errorf("%s=%q, want %q:\n%s", ResultMarker, got, ResultReady, r.out)
			}
			if !r.called("kiro-cli installer --force") {
				t.Errorf("the installer must get --force, or it refuses to replace an existing kiro-cli; calls: %q", r.log)
			}
			// Kiro Crew comes from its official installer, piped to sh, and
			// a re-run installs it again (Issue #156).
			if !r.called("curl -fsSL https://download.crew.kiro.dev/cli.sh") || !r.called("kirocrew installer ran under sh") {
				t.Errorf("Kiro Crew must be installed with `curl -fsSL https://download.crew.kiro.dev/cli.sh | sh`; calls: %q", r.log)
			}
			want := "kirocrew installed (fresh)"
			if tc.preinstalled {
				want = "kirocrew installed (over an existing install)"
			}
			if !r.called(want) {
				t.Errorf("want %q; calls: %q", want, r.log)
			}
			if r.called("kiro-cli crew") {
				t.Errorf("Kiro Crew is not installed through kiro-cli any more; calls: %q", r.log)
			}
			// The AppArmor precondition: nothing under ~/.kiro is group- or
			// world-writable when the service is installed.
			err := filepath.Walk(filepath.Join(r.home, ".kiro"), func(p string, fi os.FileInfo, err error) error {
				if err == nil && fi.Mode().Perm()&0o022 != 0 {
					t.Errorf("%s is %v: the service install would refuse", p, fi.Mode().Perm())
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			// The PATH line is added once, even on a re-run.
			bashrc, _ := os.ReadFile(filepath.Join(r.home, ".bashrc"))
			if n := strings.Count(string(bashrc), `export PATH="$HOME/.local/bin:$PATH"`); n != 1 {
				t.Errorf("~/.bashrc carries the PATH line %d times, want 1", n)
			}
		})
	}
}

// TestInstallScriptRegressionReinstallWithoutForce replays the installer
// line as shipped before --force on an instance that already has
// kiro-cli, and expects it to fail the way it failed on a live instance:
// the installer refuses to replace kiro-cli without a terminal, the
// inner shell stops before the service install, and the result is
// failed. This proves the harness models the refusal, so the passing
// re-run in TestInstallScriptInstallsTheGatewayService is meaningful.
func TestInstallScriptRegressionReinstallWithoutForce(t *testing.T) {
	broken := strings.Replace(InstallScript(),
		"curl -fsSL https://cli.kiro.dev/install | bash -s -- --force",
		"curl -fsSL https://cli.kiro.dev/install | bash", 1)
	if broken == InstallScript() {
		t.Fatal("the installer line is not in the script; update this test")
	}
	r := runInstallScript(t, broken, true)
	if !strings.Contains(r.out, "Re-run with --force to replace it") {
		t.Fatalf("the stub installer no longer refuses to replace kiro-cli:\n%s", r.out)
	}
	if r.called("service installed") || r.result() != ResultFailed || !strings.Contains(r.out, setupFailed) {
		t.Errorf("want the setup to stop before the service install and be reported as failed; calls %q:\n%s", r.log, r.out)
	}
	if !strings.Contains(r.out, "nakama-fragment-returned") {
		t.Errorf("a failed re-run must return control to the including script:\n%s", r.out)
	}
}

// TestInstallScriptFailureIsBestEffortWhenTheDownloadFails pins the
// pipefail behaviour with an actual failing download: no kiro-cli is
// installed, nothing else runs, the fragment warns and returns.
func TestInstallScriptFailureIsBestEffortWhenTheDownloadFails(t *testing.T) {
	failing := strings.Replace(InstallScript(),
		"curl -fsSL https://cli.kiro.dev/install | bash -s -- --force",
		"curl -fsSL https://cli.kiro.dev/install && false | bash -s -- --force", 1)
	if failing == InstallScript() {
		t.Fatal("the download line is not in the script; update this test")
	}
	r := runInstallScript(t, failing, false)
	if r.called("kiro-cli") || r.called("kirocrew installer") || r.called("service installed") {
		t.Errorf("nothing may run after a failed download; calls: %q", r.log)
	}
	if !strings.Contains(r.out, "WARNING") || !strings.Contains(r.out, "nakama-fragment-returned") {
		t.Errorf("want the warning and control back in the caller:\n%s", r.out)
	}
}

// TestInstallScriptReportsAFailedKiroCrewInstaller: the Kiro Crew
// installer fails when its download fails, and ends with 3 on a first
// install where its default engine cannot run (Issue #156). Either way
// the setup stops before the service install, is reported as failed,
// and returns to the including script.
func TestInstallScriptReportsAFailedKiroCrewInstaller(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  string
		ran  bool // the installer itself ran
	}{
		{"the download fails", "NAKAMA_STUB_CURL_FAIL=download.crew.kiro.dev", false},
		{"the installer ends with 3", "NAKAMA_STUB_CREW_EXIT=3", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runInstallScriptOn(t, InstallScript(), installHost{env: []string{tc.env}})
			if got := r.called("kirocrew installer"); got != tc.ran {
				t.Errorf("installer ran = %v, want %v; calls: %q", got, tc.ran, r.log)
			}
			if r.called("kirocrew service") || r.result() != ResultFailed || !strings.Contains(r.out, setupFailed) {
				t.Errorf("want the setup to stop before the service install and be reported as failed; calls %q:\n%s", r.log, r.out)
			}
			if !strings.Contains(r.out, "nakama-fragment-returned") {
				t.Errorf("a failed install must return control to the including script:\n%s", r.out)
			}
		})
	}
}

// The tests below run the install on a kernel that restricts
// unprivileged user namespaces (Issue #149), where the gateway can start
// agents only under the kirocrew-userns AppArmor profile.

const (
	restrictedKernel = "1"
	cannotStart      = "WARNING Kiro Crew is installed but cannot start agents"
	setupFailed      = "WARNING Kiro CLI / Kiro Crew setup failed"
	theFix           = "chmod -R go-w ~/.kiro && kirocrew service install"
)

// TestInstallScriptChecksTheGatewayProfile covers how the check reads
// the label the kernel reports for the gateway.
func TestInstallScriptChecksTheGatewayProfile(t *testing.T) {
	for _, tc := range []struct {
		name  string
		host  installHost
		want  string // the NAKAMA_KIRO value
		label string // the label the warning must quote, if any
	}{
		{name: "profile attached", host: installHost{restrict: restrictedKernel}, want: ResultReady},
		{name: "profile attached, enforce mode", want: ResultReady,
			host: installHost{restrict: restrictedKernel, env: []string{"NAKAMA_STUB_LABEL=kirocrew-userns (enforce)"}}},
		{name: "older kernel: attr/current with a NUL", want: ResultReady,
			host: installHost{restrict: restrictedKernel, env: []string{"NAKAMA_STUB_ATTR=legacy"}}},
		{name: "profile not attached, e.g. without apparmor_parser", want: ResultUnconfined, label: "unconfined",
			host: installHost{restrict: restrictedKernel, env: []string{"NAKAMA_STUB_LABEL=unconfined"}}},
		{name: "another profile whose name starts the same", want: ResultUnconfined, label: "kirocrew-userns-x (enforce)",
			host: installHost{restrict: restrictedKernel, env: []string{"NAKAMA_STUB_LABEL=kirocrew-userns-x (enforce)"}}},
		{name: "older kernel without the profile", want: ResultUnconfined, label: "unconfined",
			host: installHost{restrict: restrictedKernel, env: []string{"NAKAMA_STUB_ATTR=legacy", "NAKAMA_STUB_LABEL=unconfined"}}},
		{name: "profile not attached, under xtrace like the user-data", want: ResultUnconfined, label: "unconfined",
			host: installHost{restrict: restrictedKernel, xtrace: true, env: []string{"NAKAMA_STUB_LABEL=unconfined"}}},
		{name: "profile attached, under xtrace like the user-data", want: ResultReady,
			host: installHost{restrict: restrictedKernel, xtrace: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runInstallScriptOn(t, InstallScript(), tc.host)
			if got := r.result(); got != tc.want {
				t.Fatalf("%s=%q, want %q:\n%s", ResultMarker, got, tc.want, r.out)
			}
			if !r.called("systemctl show -p MainPID --value kirocrew.service") {
				t.Errorf("the gateway PID must come from systemd; calls %q", r.log)
			}
			if !strings.Contains(r.out, "nakama-fragment-returned") {
				t.Errorf("the fragment must return to its caller:\n%s", r.out)
			}
			if strings.Contains(r.out, "null byte") {
				t.Errorf("the NUL in the label must be removed before bash reads it:\n%s", r.out)
			}
			if tc.want == ResultReady {
				if strings.Contains(r.out, "WARNING") || !strings.Contains(r.out, "nakama: Kiro CLI and Kiro Crew ready") {
					t.Errorf("want the ready message and no warning:\n%s", r.out)
				}
				return
			}
			cause := "runs without the kirocrew-userns AppArmor profile (label: " + tc.label + ")"
			for _, w := range []string{cause, "refuses to start agents", theFix, "kirocrew doctor", cannotStart} {
				if !strings.Contains(r.out, w) {
					t.Errorf("the output lacks %q:\n%s", w, r.out)
				}
			}
			if strings.Index(r.out, cause) > strings.Index(r.out, cannotStart) {
				t.Errorf("the cause and the fix must come before the WARNING:\n%s", r.out)
			}
			if strings.Contains(r.out, "Kiro CLI and Kiro Crew ready") || strings.Contains(r.out, setupFailed) {
				t.Errorf("an unconfined gateway is neither ready nor a failed setup:\n%s", r.out)
			}
		})
	}
}

// TestInstallScriptDetectsTheProfileKirocrewSkipped is the counterpart of
// TestInstallScriptRegressionIssue79 for Issue #149: without the chmod,
// the (0.14.3) service install skips the profile, warns and exits 0, as
// on the instance in the Issue. The check, not the exit status, has to
// catch it. This proves the harness reproduces the real failure, so the
// passing tests above are meaningful.
func TestInstallScriptDetectsTheProfileKirocrewSkipped(t *testing.T) {
	broken := strings.Replace(InstallScript(), `chmod -R go-w "$HOME/.kiro"`, `true`, 1)
	if broken == InstallScript() {
		t.Fatal("the chmod is not in the script; update this test")
	}
	r := runInstallScriptOn(t, broken, installHost{preinstalled: true, restrict: restrictedKernel})
	if !r.called("service installed, profile skipped") || !strings.Contains(r.out, "Warning: AppArmor profile not installed") {
		t.Fatalf("the stub no longer models a service install that skips the profile; calls %q:\n%s", r.log, r.out)
	}
	if got := r.result(); got != ResultUnconfined {
		t.Errorf("%s=%q, want %q:\n%s", ResultMarker, got, ResultUnconfined, r.out)
	}
	if strings.Contains(r.out, "Kiro CLI and Kiro Crew ready") || !strings.Contains(r.out, cannotStart) {
		t.Errorf("a skipped profile must be reported, not called ready:\n%s", r.out)
	}
}

// TestInstallScriptSkipsTheCheckWithoutTheRestriction: without
// kernel.apparmor_restrict_unprivileged_userns=1 the gateway needs no
// profile, so systemd is not even asked.
func TestInstallScriptSkipsTheCheckWithoutTheRestriction(t *testing.T) {
	for _, restrict := range []string{"", "0"} {
		r := runInstallScriptOn(t, InstallScript(), installHost{restrict: restrict, env: []string{"NAKAMA_STUB_LABEL=unconfined"}})
		if got := r.result(); got != ResultReady {
			t.Errorf("sysctl %q: %s=%q, want %q:\n%s", restrict, ResultMarker, got, ResultReady, r.out)
		}
		if r.called("systemctl") || strings.Contains(r.out, "WARNING") {
			t.Errorf("sysctl %q: no check and no warning expected; calls %q:\n%s", restrict, r.log, r.out)
		}
	}
}

// TestInstallScriptWaitsForTheGatewayPID: systemd reports MainPID=0 (or
// nothing) while the service is still starting; the check asks again.
func TestInstallScriptWaitsForTheGatewayPID(t *testing.T) {
	r := runInstallScriptOn(t, InstallScript(), installHost{restrict: restrictedKernel, mainPIDQueue: []string{"0", "0"}})
	if got := r.result(); got != ResultReady {
		t.Fatalf("%s=%q, want %q:\n%s", ResultMarker, got, ResultReady, r.out)
	}
	if n := r.count("systemctl show"); n != 3 {
		t.Errorf("systemctl show ran %d times, want 3 (0, 0, then the PID); calls %q", n, r.log)
	}
	if n := r.count("sleep 1"); n != 2 {
		t.Errorf("slept %d times, want 2; calls %q", n, r.log)
	}
}

// TestInstallScriptReportsAGatewayThatDoesNotRun: when the service never
// gets a process, the check gives up after 10 tries and the install is
// reported as failed.
func TestInstallScriptReportsAGatewayThatDoesNotRun(t *testing.T) {
	r := runInstallScriptOn(t, InstallScript(), installHost{restrict: restrictedKernel, env: []string{"NAKAMA_STUB_GATEWAY=down"}})
	if got := r.result(); got != ResultFailed {
		t.Fatalf("%s=%q, want %q:\n%s", ResultMarker, got, ResultFailed, r.out)
	}
	if n := r.count("systemctl show"); n != 10 {
		t.Errorf("systemctl show ran %d times, want 10", n)
	}
	if n := r.count("sleep 1"); n != 9 {
		t.Errorf("slept %d times, want 9 (none after the last try)", n)
	}
	for _, w := range []string{"the Kiro Crew gateway (kirocrew.service) is not running", setupFailed, "nakama-fragment-returned"} {
		if !strings.Contains(r.out, w) {
			t.Errorf("the output lacks %q:\n%s", w, r.out)
		}
	}
}
