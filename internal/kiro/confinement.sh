# Can the Kiro Crew gateway build its agent sandbox? 0 yes, 1 it runs
# without its AppArmor profile, 2 it is not running (Issue #149). See
# ConfinementCheckScript in kiro.go. Run as root; no single quotes.
nakama_kirocrew_confinement_check() {
  local restrict="" pid="" label="" attr="" try=""
  restrict="$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null || true)"
  if [ "${restrict}" != 1 ]; then
    return 0
  fi
  for try in 1 2 3 4 5 6 7 8 9 10; do
    pid="$(systemctl show -p MainPID --value kirocrew.service 2>/dev/null || true)"
    case "${pid}" in
      "" | 0 | *[!0-9]*) pid="" ;;
      *) break ;;
    esac
    if [ "${try}" != 10 ]; then sleep 1; fi
  done
  if [ -z "${pid}" ]; then
    echo "nakama: the Kiro Crew gateway (kirocrew.service) is not running; see \`kirocrew service status\` as ubuntu." >&2
    return 2
  fi
  for attr in "/proc/${pid}/attr/apparmor/current" "/proc/${pid}/attr/current"; do
    if [ -r "${attr}" ]; then
      label="$(tr -d "\000" < "${attr}" 2>/dev/null || true)"
      if [ -n "${label}" ]; then break; fi
    fi
  done
  if [ "${label%% *}" = kirocrew-userns ]; then
    return 0
  fi
  echo "nakama: the Kiro Crew gateway runs without the kirocrew-userns AppArmor profile (label: ${label:-unreadable})," >&2
  echo "nakama: so this kernel keeps it from building its sandbox: it refuses to start agents, Apps and MCP servers." >&2
  echo "nakama: fix it as ubuntu: chmod -R go-w ~/.kiro && kirocrew service install (then \`kirocrew doctor\` if it persists)" >&2
  return 1
}
