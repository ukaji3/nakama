package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ukaji3/nakama/internal/awsx"
	"github.com/ukaji3/nakama/internal/service"
)

func newAWSUpdateCommand() *cobra.Command {
	var keep int32
	var yes bool
	cmd := &cobra.Command{
		Use:   "update <name>",
		Short: "Update an instance (auto-backup, apt dist-upgrade, code-server, AWS CLI, Kiro CLI, Kiro Crew)",
		Long: `Brings an existing nakama instance up to date in one step:

  1. Takes a pre-update backup (root EBS snapshot).
  2. Starts the instance if it is stopped.
  3. Runs ` + "`apt-get update && apt-get dist-upgrade -y`" + `, installs the
     latest code-server, updates the AWS CLI (when it was installed with
     AWS's installer; instances created before nakama did that keep their
     snap), runs ` + "`kiro-cli update`" + ` when Kiro CLI is installed and, when
     Kiro Crew is installed, runs ` + "`kirocrew update`" + ` and
     ` + "`kirocrew service install`" + `, which also attaches Kiro Crew's AppArmor
     profile again and restarts it. All of this runs via SSM Run Command;
     the full output is in /var/log/nakama-update.log on the instance.
  4. Reboots only if a kernel/library update requires it (was-running case).
  5. Restores the instance's original power state (stops it again if it
     was stopped), even if the update fails.

A failed Kiro CLI or Kiro Crew update does not fail the command; it is
reported as a warning. So is a Kiro Crew gateway that runs without its
AppArmor profile on a kernel that restricts user namespaces (it cannot
start agents then); the warning names the command that fixes it.
Restarting Kiro Crew ends its running sessions.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := withCancel(cmd)
			name := args[0]

			if !yes {
				ok, err := confirmUpdate(cmd.OutOrStdout(), name)
				if err != nil {
					return err
				}
				if !ok {
					return errors.New("aborted")
				}
			}

			clients, err := awsx.NewClients(ctx)
			if err != nil {
				return err
			}
			out, err := service.NewService(clients).Update(ctx, service.UpdateInput{
				Name: name,
				Keep: keep,
			})
			if err != nil {
				return err
			}

			if out.KiroCLIUpdateFailed {
				_, _ = fmt.Fprint(cmd.ErrOrStderr(), kiroCLIUpdateWarning(name))
			}
			if w := kiroCrewUpdateWarning(name, out.KiroCrew); w != "" {
				_, _ = fmt.Fprint(cmd.ErrOrStderr(), w)
			}
			return renderOutput(cmd.OutOrStdout(), global.Output, out, updateSummary(name, out))
		},
	}
	cmd.Flags().Int32Var(&keep, "keep", 0, "Keep only the newest N backups after the pre-update snapshot (0 = keep all)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip the confirmation prompt")
	return cmd
}

// updateSummary is the text output of a finished update. Pure function:
// unit-tested.
func updateSummary(name string, out *service.UpdateResult) string {
	parts := []string{"backup " + out.BackupLabel}
	if out.CodeServerVersion != "" {
		parts = append(parts, "code-server "+out.CodeServerVersion)
	}
	if out.AWSCLIVersion != "" {
		parts = append(parts, "AWS CLI "+out.AWSCLIVersion)
	}
	switch {
	case out.KiroCLIUpdateFailed:
		parts = append(parts, "Kiro CLI update FAILED")
	case out.KiroCLIVersion != "":
		parts = append(parts, "Kiro CLI "+out.KiroCLIVersion)
	}
	switch out.KiroCrew {
	case service.KiroCrewUpdated:
		parts = append(parts, "Kiro Crew updated and restarted")
	case service.KiroCrewUnconfined:
		parts = append(parts, "Kiro Crew updated but CANNOT START AGENTS")
	case service.KiroCrewFailed:
		parts = append(parts, "Kiro Crew update FAILED")
	}
	msg := fmt.Sprintf("updated: %s (%s)", name, strings.Join(parts, ", "))
	switch {
	case out.Rebooted:
		msg += " [rebooted]"
	case out.RebootPending:
		msg += " [kernel update applies on next start]"
	}
	return msg
}

// kiroCLIUpdateWarning is the stderr warning for a failed `kiro-cli
// update` (Issue #158). Pure function: unit-tested.
func kiroCLIUpdateWarning(name string) string {
	return fmt.Sprintf("warning: kiro-cli update failed on %s; run it there as ubuntu "+
		"(nakama aws shell %s 'kiro-cli update') to see why\n", name, name)
}

// kiroCrewUpdateWarning is the stderr warning for a Kiro Crew update
// that did not end in a gateway that can start agents, or "". Pure
// function: unit-tested.
func kiroCrewUpdateWarning(name, result string) string {
	switch result {
	case service.KiroCrewFailed:
		return fmt.Sprintf("warning: kirocrew update or kirocrew service install failed on %s, or its gateway did not start; "+
			"run them there as ubuntu (\"nakama aws shell %s\") to see why\n", name, name)
	case service.KiroCrewUnconfined:
		return fmt.Sprintf("warning: Kiro Crew on %s was updated, but its gateway runs without the kirocrew-userns AppArmor profile, "+
			"so it refuses to start agents, Apps and MCP servers. Fix it with:\n"+
			"  nakama aws shell %s 'chmod -R go-w ~/.kiro && kirocrew service install'\n"+
			"and run kirocrew doctor there if that does not help (details: /var/log/nakama-update.log on the instance)\n",
			name, name)
	}
	return ""
}

// confirmUpdate prompts before an update, which is disruptive (apt
// dist-upgrade, code-server and Kiro Crew restarts, possible
// reboot/start/stop).
func confirmUpdate(w interface{ Write([]byte) (int, error) }, name string) (bool, error) {
	if _, err := fmt.Fprintf(asWriter(w),
		"Update %q (auto-backup, apt dist-upgrade, code-server, AWS CLI, Kiro CLI, Kiro Crew)? "+
			"The instance may be started, rebooted, and/or stopped, and Kiro Crew is restarted. [y/N]: ", name); err != nil {
		return false, err
	}
	return readYesNo()
}
