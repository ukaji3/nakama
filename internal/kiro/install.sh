# Installs Kiro CLI and Kiro Crew for the ubuntu user.
#
# Shared by the cloud-init user-data (where it runs by default) and by
# the `kiro` provisioning preset (where it runs on demand, e.g. for
# `nakama aws provision`). Both contexts execute as root, so every
# step drops to the ubuntu user explicitly.
#
# Fragment contract: no shebang, no `set` of its own, and it must not
# abort the enclosing script. The outer `if` captures the failure and
# the caller reports it; the instance stays usable either way. It ends
# with NAKAMA_KIRO=ready|failed|unconfined for the caller (Issue #149).

# The official installer puts binaries in ~/.local/bin but does not
# touch any shell rc file: it only prints the PATH line to add. Add it
# here so interactive logins (and `bash -lc` below) find kiro-cli.
nakama_kiro_path_line='export PATH="$HOME/.local/bin:$PATH"'
if ! grep -qF "${nakama_kiro_path_line}" /home/ubuntu/.bashrc 2>/dev/null; then
  printf '\n# Added by nakama: kiro-cli and Kiro Crew install into ~/.local/bin.\n%s\n' \
    "${nakama_kiro_path_line}" >> /home/ubuntu/.bashrc
  chown ubuntu:ubuntu /home/ubuntu/.bashrc
fi

nakama_kiro_result=failed
if sudo -u ubuntu -H bash -lc '
    set -euo pipefail
    export PATH="$HOME/.local/bin:$PATH"

    echo "nakama: installing Kiro CLI"
    # pipefail matters here: without it a failed download would feed an
    # empty script to bash, which exits 0 and installs nothing. --force:
    # without a terminal the installer refuses to replace an existing
    # kiro-cli, which made every `provision --preset kiro` re-run fail.
    curl -fsSL https://cli.kiro.dev/install | bash -s -- --force

    echo "nakama: installing Kiro Crew"
    # `kiro-cli crew` installs Kiro Crew when it is missing and then runs
    # the Kiro Crew CLI with the remaining arguments ("Arguments forwarded
    # to the Kiro Crew CLI"). `-y` answers the install prompt; after `--`,
    # `--version` goes to kirocrew, which just prints its version, so the
    # step installs (or finds) Kiro Crew and exits 0. An earlier version
    # passed `install` there, which kirocrew rejects ("invalid choice"),
    # so the gateway service was never installed (Issue #79).
    "$HOME/.local/bin/kiro-cli" crew -y -- --version

    # `kirocrew service install` attaches an AppArmor profile with an
    # unprivileged userns grant to the launcher, and skips it while a
    # directory on that path is group- or world-writable: another local
    # user could swap the launcher and inherit the grant. It skips with
    # only a warning and exits 0, hence the check after this shell. The
    # Kiro Crew installer (cli.sh) now masks group/other write itself,
    # but trees it made earlier under the umask 0002 of ubuntu are 0775.
    echo "nakama: tightening ~/.kiro for the AppArmor profile"
    chmod -R go-w "$HOME/.kiro"

    echo "nakama: installing the Kiro Crew gateway service"
    kirocrew service install
  '; then
  # service install exits 0 even when it could not attach its profile.
  nakama_kiro_rc=0
  nakama_kirocrew_confinement_check || nakama_kiro_rc=$?
  case "${nakama_kiro_rc}" in
    0) nakama_kiro_result=ready ;;
    1) nakama_kiro_result=unconfined ;;
  esac
fi
case "${nakama_kiro_result}" in
  ready)
    echo "nakama: Kiro CLI and Kiro Crew ready" ;;
  unconfined)
    echo "nakama: WARNING Kiro Crew is installed but cannot start agents (see above); the instance is still usable." >&2 ;;
  *)
    echo "nakama: WARNING Kiro CLI / Kiro Crew setup failed; the instance is still usable." >&2
    echo "nakama: WARNING retry with \`nakama aws provision <name> --preset kiro\`." >&2 ;;
esac
echo "NAKAMA_KIRO=${nakama_kiro_result}"
