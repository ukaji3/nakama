package cli

import (
	"strings"
	"testing"

	"github.com/ukaji3/nakama/internal/service"
)

func TestUpdateSummary(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   service.UpdateResult
		want []string
		not  []string
	}{
		{
			name: "everything updated",
			in: service.UpdateResult{BackupLabel: "preupdate-1", CodeServerVersion: "4.200.0",
				AWSCLIVersion: "2.38.1", KiroCrew: service.KiroCrewUpdated, Rebooted: true},
			want: []string{"updated: dev01 (backup preupdate-1, code-server 4.200.0, AWS CLI 2.38.1, Kiro Crew updated and restarted) [rebooted]"},
		},
		{
			name: "older instance without the official CLI or Kiro",
			in:   service.UpdateResult{BackupLabel: "preupdate-1", CodeServerVersion: "4.200.0"},
			want: []string{"updated: dev01 (backup preupdate-1, code-server 4.200.0)"},
			not:  []string{"AWS CLI", "Kiro"},
		},
		{
			name: "Kiro CLI updated",
			in:   service.UpdateResult{BackupLabel: "preupdate-1", AWSCLIVersion: "2.38.1", KiroCLIVersion: "3.10.2", KiroCrew: service.KiroCrewUpdated},
			want: []string{"AWS CLI 2.38.1, Kiro CLI 3.10.2, Kiro Crew updated and restarted"},
			not:  []string{"FAILED"},
		},
		{
			name: "Kiro CLI update failed",
			in:   service.UpdateResult{BackupLabel: "preupdate-1", KiroCLIUpdateFailed: true, KiroCrew: service.KiroCrewUpdated},
			want: []string{"Kiro CLI update FAILED", "Kiro Crew updated and restarted"},
		},
		{
			name: "Kiro Crew updated, but its gateway cannot start agents",
			in:   service.UpdateResult{BackupLabel: "preupdate-1", CodeServerVersion: "4.200.0", KiroCrew: service.KiroCrewUnconfined},
			want: []string{"Kiro Crew updated but CANNOT START AGENTS"},
			not:  []string{"restarted", "FAILED"},
		},
		{
			name: "bare with a failed Kiro Crew update",
			in:   service.UpdateResult{BackupLabel: "preupdate-1", AWSCLIVersion: "2.38.1", KiroCrew: service.KiroCrewFailed, RebootPending: true},
			want: []string{"AWS CLI 2.38.1", "Kiro Crew update FAILED", "[kernel update applies on next start]"},
			not:  []string{"code-server"},
		},
	}
	for _, c := range cases {
		got := updateSummary("dev01", &c.in)
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q lacks %q", c.name, got, w)
			}
		}
		for _, n := range c.not {
			if strings.Contains(got, n) {
				t.Errorf("%s: %q must not mention %q", c.name, got, n)
			}
		}
	}
}

// TestKiroCrewUpdateWarning: the stderr warning names what went wrong
// and, for a gateway without its AppArmor profile, the command that
// fixes it (Issue #149).
func TestKiroCrewUpdateWarning(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		result string
		want   []string
	}{
		{service.KiroCrewUpdated, nil},
		{"", nil},
		{service.KiroCrewFailed, []string{"warning: kirocrew update or kirocrew service install failed on dev01",
			"or its gateway did not start", `"nakama aws shell dev01"`}},
		{service.KiroCrewUnconfined, []string{"warning: Kiro Crew on dev01 was updated",
			"runs without the kirocrew-userns AppArmor profile", "refuses to start agents",
			"  nakama aws shell dev01 'chmod -R go-w ~/.kiro && kirocrew service install'\n",
			"kirocrew doctor", "/var/log/nakama-update.log"}},
	} {
		got := kiroCrewUpdateWarning("dev01", c.result)
		if c.want == nil {
			if got != "" {
				t.Errorf("%q: want no warning, got %q", c.result, got)
			}
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%q: %q lacks %q", c.result, got, w)
			}
		}
		if !strings.HasSuffix(got, "\n") {
			t.Errorf("%q: the warning must end with a newline: %q", c.result, got)
		}
	}
}

// TestKiroCLIUpdateWarning: the warning names the instance and the
// command to see why (Issue #158).
func TestKiroCLIUpdateWarning(t *testing.T) {
	t.Parallel()
	got := kiroCLIUpdateWarning("dev01")
	for _, w := range []string{"warning: kiro-cli update failed on dev01", "nakama aws shell dev01 'kiro-cli update'"} {
		if !strings.Contains(got, w) {
			t.Errorf("%q lacks %q", got, w)
		}
	}
	if !strings.HasSuffix(got, "\n") {
		t.Errorf("the warning must end with a newline: %q", got)
	}
}
