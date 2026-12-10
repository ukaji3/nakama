// Package kiro carries the one copy of the shell steps that install
// Kiro CLI and Kiro Crew on a nakama instance (Issue #68), and of the
// check that the installed Kiro Crew gateway can start agents (Issue
// #149).
//
// Two call sites need the exact same install steps and must not drift:
//
//   - internal/userdata embeds them in the cloud-init user-data, where
//     they run on every create unless `--no-kiro` is given.
//   - internal/service exposes them as the `kiro` provisioning preset,
//     so `nakama aws provision <name> --preset kiro` can re-run them
//     on an existing instance.
//
// The check is shared with a third one, the `nakama aws update` script
// (internal/service), which reinstalls the gateway service after
// `kirocrew update` (Issue #147).
//
// The fragments assume they are executed as root by a bash script that
// may have `set -e` (and `-x`) in effect; the install drops to the
// ubuntu user itself and swallows its own failures (see install.sh).
package kiro

import _ "embed"

//go:embed install.sh
var installScript string

//go:embed confinement.sh
var confinementScript string

// ResultMarker is the key of the last line InstallScript prints,
// NAKAMA_KIRO=<value>, with one of the Result* values. The install
// itself never fails its caller, so a caller that can read the output
// (`provision --preset kiro`) learns the outcome from this line.
const ResultMarker = "NAKAMA_KIRO"

// Values of the ResultMarker line.
const (
	// ResultReady: Kiro CLI and Kiro Crew are installed, and the
	// gateway service runs and can build its agent sandbox.
	ResultReady = "ready"
	// ResultFailed: a step failed, or the gateway is not running after
	// `kirocrew service install`.
	ResultFailed = "failed"
	// ResultUnconfined: the gateway runs, but without the
	// kirocrew-userns AppArmor profile on a kernel that restricts
	// unprivileged user namespaces, so it refuses to start agents.
	ResultUnconfined = "unconfined"
)

// InstallScript returns the shell fragment that installs Kiro CLI and
// Kiro Crew for the ubuntu user. The returned text carries no shebang
// and never aborts the script that includes it: a failing install is
// reported as a warning, because the instance is usable without it.
// It starts with ConfinementCheckScript, which it calls after
// `kirocrew service install`, and ends by printing the ResultMarker
// line.
func InstallScript() string { return confinementScript + installScript }

// ConfinementCheckScript returns the shell fragment that defines
// nakama_kirocrew_confinement_check. Called as root after `kirocrew
// service install`, the function returns
//
//   - 0 when the kernel does not restrict unprivileged user namespaces
//     (kernel.apparmor_restrict_unprivileged_userns is absent or not
//     1), or when the gateway (the MainPID of kirocrew.service) runs
//     under the kirocrew-userns AppArmor profile;
//   - 1 when the gateway runs without that profile, so it refuses to
//     start agents, Apps and MCP servers (SandboxUnavailableError);
//   - 2 when the gateway is not running, after asking systemd for its
//     MainPID once a second for up to 10 seconds;
//
// and explains 1 and 2 on stderr, with the fix for 1.
//
// The exit status and the output of `kirocrew service install` cannot
// tell: it exits 0 when it could not attach the profile (Kiro Crew
// treats the profile as a hardening step that must never fail an
// install), and when apparmor_parser is missing it reports the profile
// as "not needed" without any warning. The label the kernel reports for
// the running gateway can, read the way `kirocrew doctor` reads it:
// /proc/<pid>/attr/apparmor/current, else /proc/<pid>/attr/current,
// NULs removed, and the first word compared with the profile name
// ("kirocrew-userns (enforce)" and "kirocrew-userns (unconfined)" both
// pass; "unconfined" and other profiles do not).
//
// The fragment prints nothing on success and never prints what
// kirocrew prints (`kirocrew restart` shows a URL with an access
// token). It carries no single quote, so it would also fit inside a
// `bash -lc '...'` payload. Its comments are kept short because it is
// part of the user-data, which EC2 limits to 16 KB.
func ConfinementCheckScript() string { return confinementScript }
