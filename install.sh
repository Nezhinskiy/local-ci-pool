#!/usr/bin/env bash
# Install, upgrade or remove the pool on this Mac or Linux host.
#
#   install.sh [--version vX.Y.Z] [--dry-run] [--replace-other-user]
#   install.sh --uninstall [--dry-run]
#
# The release archive is downloaded with gh and its build provenance is verified
# before anything is placed; a failed verification installs nothing. On macOS the
# script writes the binary, one launchd agent and its log directory; on Linux the
# binary and, with sudo, one systemd system unit that runs the pool as you.
# Neither it nor the pool writes configuration: `config.toml` is yours.
#
# macOS ships bash 3.2, so this script avoids newer bash features.
set -euo pipefail

# sysctl lives in /usr/sbin, which a plain user PATH may lack.
PATH="$PATH:/usr/sbin:/sbin"

REPO="shuntman/shuntman"
LABEL="io.github.shuntman"

SUPPORT_DIR="$HOME/Library/Application Support/shuntman"
BIN_DIR="$SUPPORT_DIR/bin"
BIN="$BIN_DIR/shuntman"
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"
LOG_DIR="$HOME/Library/Logs/shuntman"
# The settings file the installed pool reads. The pool does not inherit
# your shell's environment (its agent sets PATH only), so a shell's
# XDG_CONFIG_HOME does not reach it, and it resolves ~/.config, or the macOS
# fallback beside bin/ when only that file exists. This script assumes that no
# XDG_CONFIG_HOME was set for launchd itself with launchctl setenv, which would
# reach the pool (launchctl getenv XDG_CONFIG_HOME prints such a value).
SETTINGS_XDG="$HOME/.config/shuntman/config.toml"
SETTINGS_MAC="$SUPPORT_DIR/config.toml"
DOMAIN="gui/$(id -u)"
OS="$(uname -s)"
# Tests point ROOT at a directory that stands in for / on Linux: the kernel
# release, systemd's run directory and the unit directory are read under it.
ROOT="${LOCAL_CI_INSTALL_ROOT:-}"

# A stopping pool drains for at most 40 minutes plus 3 to clean up. The
# installer sends it SIGTERM itself and waits up to WAIT_LIMIT for its process
# to exit, then as long again for launchd to let go of the agent and for the
# health address to come free. launchd is not trusted with the drain: macOS
# clamps a LaunchAgent's ExitTimeOut to 60 s (the plist's 2700 is reported as
# "exit timeout = 60" by launchctl print on macOS 27.0.1), and SIGKILLs the
# pool then. The knobs below exist so that the tests do not wait for real.
WAIT_LIMIT="${LOCAL_CI_INSTALL_WAIT_LIMIT:-2760}"
# STOP_MINUTES is the longest stop of the pool, its drain plus the work after
# it (stop_seconds in "shuntman print-defaults"), rounded up; messages only.
STOP_MINUTES=43
WAIT_POLL="${LOCAL_CI_INSTALL_POLL:-2}"
WAIT_PROGRESS="${LOCAL_CI_INSTALL_PROGRESS:-60}"
HEALTH_POLL="${LOCAL_CI_INSTALL_HEALTH_POLL:-2}"

DRY=0
UNINSTALL=0
REPLACE_OTHER=0
VERSION=""
# NEW_VERSION is the version the downloaded binary reports; /healthz must
# report the same once it is loaded.
NEW_VERSION=""
TMP=""
# STOPPED is 1 from the moment the installer asks the old pool to stop until
# the new one is loaded; a failure in between leaves no pool running.
STOPPED=0

say() { printf '%s\n' "$*"; }
warn() { printf 'install.sh: %s\n' "$*" >&2; }
die() {
  warn "$*"
  exit 1
}

# The OS's paths and words; the macOS values are the ones set above.
WSL=0
RESERVE_GIB=2
SLOT_NEED="(6 GB and 2 CPUs); raise the Docker VM's memory limit"
GH_INSTALL="run: brew install gh"
DOCKER_DOWN="Docker is not answering; start Docker"
ROOT_REFUSAL="do not run this as root: the pool is a per-user launchd agent (gui/<uid>) and uses your gh login"
case "$OS" in
  Darwin) ;;
  Linux)
    SUPPORT_DIR="$HOME/.local/share/shuntman"
    BIN_DIR="$SUPPORT_DIR/bin"
    BIN="$BIN_DIR/shuntman"
    SETTINGS_MAC=""
    SERVICE="shuntman"
    UNIT="$ROOT/etc/systemd/system/$SERVICE.service"
    ME="$(id -un)"
    RESERVE_GIB=8
    SLOT_NEED="(on Linux one slot needs 12 GB of memory and 2 CPUs, since 8 GB stays with the host)"
    GH_INSTALL="install gh 2.68 or newer (cli.github.com/packages)"
    DOCKER_DOWN="Docker is not answering; start Docker; is your user in the docker group? (log out and in after usermod -aG docker)"
    ROOT_REFUSAL="run install.sh as the user the pool runs as, not with sudo: the unit runs the pool as that user, with that user's gh login and Docker access"
    ;;
  *) die "the pool runs on macOS and Linux, not $OS" ;;
esac

usage() {
  if [ "$OS" = Linux ]; then
    cat <<'EOF'
usage: install.sh [--version vX.Y.Z] [--dry-run] [--replace-other-user]
       install.sh --uninstall [--dry-run]

  --version vX.Y.Z      install this release instead of the latest
  --dry-run             verify the release, then print what would be placed or
                        run, every sudo command included
  --replace-other-user  replace the pool another user installed on this host
                        (one pool runs per host)
  --uninstall           stop the pool (sudo systemctl stop, which waits until it
                        has finished its jobs and exited, up to 45 minutes),
                        disable and remove its systemd unit, delete this
                        machine's heartbeat variables (shuntman forget), then
                        remove the binary

The pool runs as a systemd system unit with User= set to you, so installing,
upgrading and removing it run sudo for systemctl, journalctl (only when the
journal is not readable without it) and the unit file. A long drain can outlast
sudo's credential cache; the installer runs sudo true after the wait, so a
password prompt may come there.
EOF
    return
  fi
  cat <<'EOF'
usage: install.sh [--version vX.Y.Z] [--dry-run]
       install.sh --uninstall [--dry-run]

  --version vX.Y.Z  install this release instead of the latest
  --dry-run         verify the release, then print what would be placed or run
  --uninstall       stop the pool (SIGTERM, then wait until it has finished
                    its jobs and exited, up to 46 minutes), unload it from
                    launchd, then delete this Mac's heartbeat variables
                    (shuntman forget), then remove the agent and the binary

An upgrade stops the running pool the same way before it replaces anything.
The installer sends the signal itself because launchd gives an agent at most
60 seconds to exit before it kills it, whatever the plist asks for.
EOF
}

# act DESCRIPTION COMMAND [ARG...] prints what it does, and does it unless
# --dry-run was given.
act() {
  local desc="$1"
  shift
  if [ "$DRY" = 1 ]; then
    say "would: $desc"
  else
    say "$desc"
    "$@"
  fi
}

cleanup() {
  local rc=$?
  if [ -n "$TMP" ]; then
    rm -rf "$TMP"
  fi
  rm -f "$BIN.new" "$PLIST.new"
  if [ "$rc" -ne 0 ] && [ "$STOPPED" = 1 ] && [ "$OS" = Linux ]; then
    warn "shuntman: systemd goes on draining the old pool, nothing restarts it, and the new one is not installed; rerun install.sh (CI falls back to hosted runners meanwhile)"
  elif [ "$rc" -ne 0 ] && [ "$STOPPED" = 1 ]; then
    warn "shuntman: the old pool is stopped and the new one is not running; rerun install.sh (CI falls back to hosted runners meanwhile)"
  fi
}
trap cleanup EXIT
# Without these, bash 3.2 runs the EXIT trap after a SIGTERM with $? = 0, so
# cleanup would not say that the old pool is stopped, and a SIGINT sent to the
# script alone does not stop it at all. Exiting from the signal's own trap
# hands cleanup the signal's status.
trap 'exit 130' INT
trap 'exit 143' TERM

parse_args() {
  while [ $# -gt 0 ]; do
    case "$1" in
      --dry-run) DRY=1 ;;
      --uninstall) UNINSTALL=1 ;;
      --replace-other-user)
        [ "$OS" = Linux ] || {
          usage >&2
          exit 2
        }
        REPLACE_OTHER=1
        ;;
      --version)
        [ $# -ge 2 ] || die "--version needs a value such as v0.1.0"
        VERSION="$2"
        shift
        ;;
      --version=*) VERSION="${1#--version=}" ;;
      -h | --help)
        usage
        exit 0
        ;;
      *)
        usage >&2
        exit 2
        ;;
    esac
    shift
  done
  if [ -n "$VERSION" ] && ! [[ "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.]+)?$ ]]; then
    die "--version must look like v0.1.0, not '$VERSION'"
  fi
  if [ "$UNINSTALL" = 1 ] && [ -n "$VERSION" ]; then
    die "--version does not apply to --uninstall"
  fi
  if [ "$(id -u)" = 0 ]; then
    die "$ROOT_REFUSAL"
  fi
}

# machine_name prints the name the pool derives from LocalHostName: lower case,
# letters and digits only, at most 12 characters.
# On Linux the name comes from the kernel's host name (uname -n, what the pool's
# os.Hostname reads), its first DNS label only.
machine_name() {
  local host name
  if [ "$OS" = Linux ]; then
    host="$(uname -n)"
    name="$(printf '%s' "${host%%.*}" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9' | cut -c1-12)"
    [ -n "$name" ] || die "the host name '$host' has no letters or digits; set a host name with letters or digits (hostnamectl set-hostname, or [network] hostname in /etc/wsl.conf)"
    printf '%s' "$name"
    return
  fi
  host="$(scutil --get LocalHostName 2>/dev/null)" || die "cannot read LocalHostName (scutil --get LocalHostName)"
  name="$(printf '%s' "$host" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9' | cut -c1-12)"
  [ -n "$name" ] || die "LocalHostName '$host' has no letters or digits; set one in System Settings > General > Sharing"
  printf '%s' "$name"
}

# slots_for MEM_BYTES CPUS prints the pool's slot count: memory rounded to the
# nearest GiB (Docker Desktop's VM reports a little under its slider), then
# min((GiB - RESERVE_GIB) / 4, CPUs / 2, 8). RESERVE_GIB is 2 for a VM Docker
# runs in (macOS, WSL2) and 8 for the host itself on bare Linux. The pool
# computes the same number; this copy only lets the installer say why it refuses.
slots_for() {
  local mem="$1" cpus="$2" gib rounded by_mem by_cpu slots
  gib=$((1 << 30))
  rounded=$(((mem + gib / 2) / gib))
  by_mem=0
  if [ "$rounded" -ge "$RESERVE_GIB" ]; then
    by_mem=$(((rounded - RESERVE_GIB) / 4))
  fi
  by_cpu=$((cpus / 2))
  slots="$by_mem"
  if [ "$by_cpu" -lt "$slots" ]; then slots="$by_cpu"; fi
  if [ "$slots" -gt 8 ]; then slots=8; fi
  printf '%s' "$slots"
}

# check_linux_host comes before every other check: a WSL distro without systemd
# hears that first. It also reads whether this is WSL2, which sizes the slots
# like a Mac's VM, and refuses to replace another user's pool unasked.
check_linux_host() {
  local release
  release="$(cat "$ROOT/proc/sys/kernel/osrelease")" || die "cannot read /proc/sys/kernel/osrelease"
  case "$(printf '%s' "$release" | tr '[:upper:]' '[:lower:]')" in
    *microsoft*) WSL=1 ;;
  esac
  if [ ! -d "$ROOT/run/systemd/system" ]; then
    if [ "$WSL" = 1 ]; then
      die "systemd is not running: add [boot] systemd=true to /etc/wsl.conf, run wsl --shutdown in Windows, and open the distro again"
    fi
    die "systemd is not running; the pool runs under systemd"
  fi
  if [ "$WSL" = 1 ]; then
    RESERVE_GIB=2
    SLOT_NEED="(6 GB and 2 CPUs in the WSL VM); raise memory= and processors= in .wslconfig"
  fi
  check_unit_owner
}

# check_unit_owner stops before replacing a pool another user installed: the
# unit name is fixed and the health port is the single-instance lock, so one
# pool runs per host. No adversary: whoever runs this has sudo and can replace
# the unit by hand. It stops an honest mistake on a shared host, a second
# developer draining and replacing the first one's pool, whose owner is not
# there to agree; its anchor is the unit's User= line, which only root writes.
# --replace-other-user is that agreement.
check_unit_owner() {
  local owner
  [ -f "$UNIT" ] || return 0
  owner="$(sed -n 's/^User=//p' "$UNIT" | head -n 1)"
  if [ -n "$owner" ] && [ "$owner" != "$ME" ]; then
    if [ "$REPLACE_OTHER" = 1 ]; then
      warn "replacing the pool $owner installed ($UNIT runs it as $owner)"
    else
      die "$UNIT runs the pool as $owner: one pool runs per host, so this would drain and replace $owner's pool. Rerun with --replace-other-user if that is what you want"
    fi
  fi
}

# unit_path prints the PATH the unit gives the pool: the directories of gh and
# git as found here, then /usr/local/bin:/usr/bin:/bin, each once.
unit_path() {
  local out="" d tool
  for tool in gh git; do
    d="$(command -v "$tool" 2> /dev/null)" || continue
    d="$(dirname "$d")"
    case ":$out:" in *":$d:"*) ;; *) out="${out:+$out:}$d" ;; esac
  done
  for d in /usr/local/bin /usr/bin /bin; do
    case ":$out:" in *":$d:"*) ;; *) out="${out:+$out:}$d" ;; esac
  done
  printf '%s' "$out"
}

# check_prerequisites refuses early, before anything is downloaded.
check_prerequisites() {
  if [ "$OS" = Linux ]; then
    check_linux_host
  fi
  command -v gh > /dev/null 2>&1 || die "gh is not installed; $GH_INSTALL"
  gh auth status > /dev/null 2>&1 || die "gh is not logged in; run: gh auth login"
  if [ "$OS" = Linux ]; then
    # A system unit has no D-Bus session, so a token in a desktop keyring is
    # out of its reach. Read it as the unit will: its PATH, HOME, nothing else.
    UNIT_PATH="$(unit_path)"
    env -i HOME="$HOME" PATH="$UNIT_PATH" gh auth token > /dev/null 2>&1 ||
      die "gh's token is in a keyring the service cannot read; log in again with gh auth login --insecure-storage, which keeps it in ~/.config/gh/hosts.yml (mode 0600)"
  fi
  command -v docker > /dev/null 2>&1 || die "docker is not installed; install Docker (Engine 28 or newer)"

  local info mem cpus
  info="$(docker info --format '{{.MemTotal}} {{.NCPU}}' 2> /dev/null)" || die "$DOCKER_DOWN"
  read -r mem cpus <<< "$info"
  if ! [[ "$mem" =~ ^[0-9]+$ && "$cpus" =~ ^[0-9]+$ ]]; then
    die "unexpected output of docker info: '$info'"
  fi
  # The runner is mounted as an image, which needs Engine API 1.48 (Docker 28).
  local api api_major api_minor
  api="$(docker version --format '{{.Server.APIVersion}}' 2> /dev/null)" || die "$DOCKER_DOWN"
  if ! [[ "$api" =~ ^([0-9]+)\.([0-9]+)$ ]]; then
    die "unexpected output of docker version: '$api'"
  fi
  api_major="${BASH_REMATCH[1]}"
  api_minor="${BASH_REMATCH[2]}"
  if [ "$api_major" -lt 1 ] || { [ "$api_major" -eq 1 ] && [ "$api_minor" -lt 48 ]; }; then
    die "Docker Engine API $api is older than 1.48 (Docker 28), which the runner's image mount needs; update Docker"
  fi
  SLOTS="$(slots_for "$mem" "$cpus")"
  MACHINE="$(machine_name)"
  if [ "$SLOTS" -lt 1 ]; then
    die "Docker has $((mem / (1 << 30))) GiB of memory and $cpus CPUs, which is too little for one runner slot $SLOT_NEED"
  fi
  say "machine: $MACHINE ($SLOTS slots; heartbeat variable SHUNTMAN_HB_$(printf '%s' "$MACHINE" | tr '[:lower:]' '[:upper:]'))"

  if [ "$OS" = Linux ]; then
    case "$(uname -m)" in
      x86_64) ARCH=amd64 HOSTED=ubuntu-24.04 ;;
      aarch64 | arm64) ARCH=arm64 HOSTED=ubuntu-24.04-arm ;;
      *) die "unsupported architecture '$(uname -m)'; releases exist for x86_64 and aarch64" ;;
    esac
    say "jobs run here as linux/$ARCH; the hosted label that matches them is $HOSTED"
    return
  fi
  # uname -m says x86_64 in a shell running under Rosetta on Apple Silicon;
  # hw.optional.arm64 is 1 on every Apple Silicon Mac, whatever the shell.
  if [ "$(sysctl -n hw.optional.arm64 2> /dev/null || true)" = 1 ]; then
    ARCH=arm64
  else
    case "$(uname -m)" in
      arm64) ARCH=arm64 ;;
      x86_64) ARCH=amd64 ;;
      *) die "unsupported architecture '$(uname -m)'; releases exist for arm64 and x86_64" ;;
    esac
  fi
}

# fetch downloads the release archive for this architecture, verifies its
# provenance and unpacks it into $TMP/x. Nothing outside $TMP is touched.
fetch() {
  TMP="$(mktemp -d)"
  if [ -z "$VERSION" ]; then
    # Name the release once, so that the download and the provenance check
    # below are about the same tag.
    VERSION="$(gh release view --repo "$REPO" --json tagName --jq .tagName)" || die "cannot find the latest release of $REPO"
    if ! [[ "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.]+)?$ ]]; then
      die "the latest release is called '$VERSION', which is not a version tag"
    fi
  fi
  local target
  target="$(printf '%s' "$OS" | tr '[:upper:]' '[:lower:]')_$ARCH"
  say "downloading $VERSION for $target"
  gh release download "$VERSION" --repo "$REPO" --pattern "*${target}*" --dir "$TMP/dl"
  set -- "$TMP"/dl/*"${target}"*
  if [ $# -ne 1 ] || [ ! -f "$1" ]; then
    die "expected exactly one $target archive in the release"
  fi
  local archive="$1"

  say "verifying the build provenance of $(basename "$archive")"
  # The archive must come from this repository's release workflow, run for
  # this very tag, on a GitHub-hosted runner when this gh can check that.
  local help deny=""
  help="$(gh attestation verify --help 2>&1 || true)"
  case "$help" in
    *--deny-self-hosted-runners*) deny="--deny-self-hosted-runners" ;;
  esac
  if ! gh attestation verify "$archive" --repo "$REPO" \
    --signer-workflow "$REPO/.github/workflows/release.yml" \
    --source-ref "refs/tags/$VERSION" ${deny:+"$deny"}; then
    die "the attestation of $(basename "$archive") did not verify; nothing was installed"
  fi

  mkdir "$TMP/x"
  tar -xzf "$archive" -C "$TMP/x"
  [ -f "$TMP/x/shuntman" ] || die "the archive has no pool binary"
  if [ "$OS" = Linux ]; then
    [ -f "$TMP/x/systemd/$SERVICE.service.tmpl" ] || die "the archive has no systemd template"
    # Read now, before the drain: render_unit works from this copy (see there).
    UNIT_TMPL="$(cat "$TMP/x/systemd/$SERVICE.service.tmpl")"
  else
    [ -f "$TMP/x/launchd/$LABEL.plist.tmpl" ] || die "the archive has no launchd template"
  fi
  chmod 0755 "$TMP/x/shuntman"
  local release
  release="$("$TMP/x/shuntman" version)"
  NEW_VERSION="${release%% *}"
  [ -n "$NEW_VERSION" ] || die "the downloaded pool does not report its version"
  say "release: $release"
}

# stage_binary and stage_plist prepare the new files next to the old ones, so
# that everything that can fail does so before the running pool is touched.
stage_binary() {
  mkdir -p "$BIN_DIR"
  install -m 0755 "$TMP/x/shuntman" "$BIN.new"
}

# commit_staged is the only step between the unload and the load: two renames.
commit_staged() {
  mv -f "$BIN.new" "$BIN"
  mv -f "$PLIST.new" "$PLIST"
}

# xml_sed_escape makes a value safe inside an XML text node and as the
# replacement text of a sed s||| command.
xml_sed_escape() {
  printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g' -e 's/[\\|&]/\\&/g'
}

stage_plist() {
  mkdir -p "$(dirname "$PLIST")" "$LOG_DIR"
  sed -e "s|@BIN@|$(xml_sed_escape "$BIN")|g" \
    -e "s|@LOG_DIR@|$(xml_sed_escape "$LOG_DIR")|g" \
    "$TMP/x/launchd/$LABEL.plist.tmpl" > "$PLIST.new"
  chmod 0644 "$PLIST.new"
  if command -v plutil > /dev/null 2>&1 && ! plutil -lint "$PLIST.new" > /dev/null; then
    rm -f "$PLIST.new"
    die "the rendered agent is not a valid property list; nothing was changed"
  fi
}

# agent_print prints what launchctl print says about the agent, or nothing
# when it is not loaded. It never fails.
agent_print() {
  launchctl print "$DOMAIN/$LABEL" 2> /dev/null || true
}

# pid_in prints the pid in launchctl print output $1: the service's own
# "pid = N" line, indented by exactly one tab (nested blocks are indented
# further). It prints nothing when there is none.
pid_in() {
  local tab line n
  tab="$(printf '\t')"
  while IFS= read -r line; do
    case "$line" in
      "${tab}pid = "*)
        n="${line#"${tab}pid = "}"
        case "$n" in
          '' | *[!0-9]*) ;;
          *)
            printf '%s' "$n"
            return 0
            ;;
        esac
        ;;
    esac
  done <<< "$1"
}

# agent_pid prints the pid launchd reports for the agent, or nothing when the
# agent is not loaded or not running.
agent_pid() {
  pid_in "$(agent_print)"
}

# launchd_let_go PID reports whether launchctl print shows that the agent no
# longer runs PID: it names another pid, or says "state = not running". An
# empty or failed print shows nothing either way.
launchd_let_go() {
  local out now
  out="$(agent_print)"
  now="$(pid_in "$out")"
  if [ -n "$now" ]; then
    [ "$now" != "$1" ]
    return
  fi
  case "$out" in
    *"state = not running"*) return 0 ;;
  esac
  return 1
}

# already_stopping PID reports whether the pool process PID was already asked
# to stop (by an earlier run of this script, or by hand): its log has the
# "stopping: draining every project" line after its own "pool starting" line,
# which names its pid. A start line without a pid (v0.1.0) counts as its own.
# The pool restores the default action of SIGTERM after the first one, so a
# second SIGTERM would kill it mid-drain.
already_stopping() {
  [ -f "$LOG_DIR/shuntman.log" ] || return 1
  awk -v pid="$1" '
    index($0, "msg=\"pool starting\"") {
      ours = ($0 !~ / pid=[0-9]/) || ($0 ~ (" pid=" pid "( |$)"))
      stopping = 0
      next
    }
    index($0, "msg=\"stopping: draining every project\"") { stopping = 1 }
    END { exit !(ours && stopping) }
  ' "$LOG_DIR/shuntman.log"
}

# stop_pool sends the running pool SIGTERM, unless it is already draining, and
# waits until its process has exited, for at most WAIT_LIMIT seconds, saying so
# every WAIT_PROGRESS seconds. The pool then finishes its running jobs (up to
# STOP_MINUTES), deletes its scale sets and exits 0, which launchd does not
# restart (KeepAlive SuccessfulExit=false). The signal comes from here and not
# from launchctl bootout: launchd clamps a LaunchAgent's exit timeout to 60 s
# and SIGKILLs a pool still draining after that, losing its running jobs.
#
# The process counts as exited when it is gone, or when launchd reports
# another pid for the agent or says it is not running: a pid reused by another
# process is not waited for. A print that fails or shows no pid without saying
# "not running" proves nothing, so the wait goes on while the process lives.
# A pool that exits non-zero mid-drain (a fatal error) is restarted by launchd
# (KeepAlive, at most once per 30 s ThrottleInterval); a new process is then
# booted out by the next step, and the jobs the old one left running are kept
# by the pool that starts after the install.
stop_pool() {
  local out pid began next waited
  out="$(agent_print)"
  pid="$(pid_in "$out")"
  if [ -z "$pid" ]; then
    case "$out" in
      *"state = running"*) warn "launchd reports the pool running but no pid; unloading it with launchctl bootout, which gives it at most 60 s to finish its jobs" ;;
      *) say "no pool is running" ;;
    esac
    return 0
  fi
  if already_stopping "$pid"; then
    say "the pool (pid $pid) is already draining; waiting for it to exit without signalling it again (a second SIGTERM would kill it)"
  else
    say "sending the pool (pid $pid) SIGTERM; it finishes its running jobs, then exits"
    if ! kill -TERM "$pid" 2> /dev/null; then
      kill -0 "$pid" 2> /dev/null || return 0 # it exited meanwhile
      STOPPED=0 # it was not signalled, so it still runs
      die "cannot signal the pool (pid $pid); nothing was changed"
    fi
  fi
  began="$SECONDS"
  next="$WAIT_PROGRESS"
  while kill -0 "$pid" 2> /dev/null && ! launchd_let_go "$pid"; do
    waited=$((SECONDS - began))
    if [ "$waited" -ge "$WAIT_LIMIT" ]; then
      STOPPED=0 # the pool is still running, so the "stopped" line would be false
      die "the pool (pid $pid) is still finishing its jobs ${waited}s after it was asked to stop. Nothing was replaced or removed. It exits once its drain ends, and launchd does not restart it then (workflows fall back to hosted runners). Do not signal it again or unload it with launchctl bootout: either kills it before its jobs finish. Run this script again after it has exited ('drained' in $LOG_DIR/shuntman.log)"
    fi
    if [ "$waited" -ge "$next" ]; then
      say "still waiting for the pool to finish its jobs and exit (${waited}s)"
      next=$((next + WAIT_PROGRESS))
    fi
    sleep "$WAIT_POLL"
  done
  say "the pool has exited"
}

# bootout_agent asks launchd to unload the agent, whose process stop_pool has
# already seen exit, so this is quick. It still does not rely on the call to
# block: wait_gone is what decides. "Not loaded" is the normal case on a first
# install.
bootout_agent() {
  local err
  if ! err="$(launchctl bootout "$DOMAIN/$LABEL" 2>&1)"; then
    case "$err" in
      *"No such process"* | *"Could not find"*) ;;
      *) warn "launchctl bootout: $err" ;;
    esac
  fi
}

# wait_gone polls launchd until it no longer knows the agent, for at most
# WAIT_LIMIT seconds, and says so every WAIT_PROGRESS seconds.
wait_gone() {
  local began="$SECONDS" next="$WAIT_PROGRESS" waited
  while launchctl print "$DOMAIN/$LABEL" > /dev/null 2>&1; do
    waited=$((SECONDS - began))
    if [ "$waited" -ge "$WAIT_LIMIT" ]; then
      STOPPED=0 # the message below says what is running
      die "launchd still has $DOMAIN/$LABEL ${waited}s after the bootout. No installed file was changed, and the pool it ran was asked to stop, so nothing serves this Mac (workflows fall back to hosted runners). Check 'launchctl print $DOMAIN/$LABEL' and $LOG_DIR/shuntman.log, then run this script again"
    fi
    if [ "$waited" -ge "$next" ]; then
      say "still waiting for launchd to unload the agent (${waited}s)"
      next=$((next + WAIT_PROGRESS))
    fi
    sleep "$WAIT_POLL"
  done
}

# wait_port_free polls the health address until nothing accepts a connection
# on it, for at most WAIT_LIMIT seconds, saying so every WAIT_PROGRESS seconds.
# launchd can stop listing an agent whose process is still draining; a new pool
# started then cannot bind the address, exits with "terminal: already running"
# and is not restarted. curl's exit status 7 is "could not connect".
wait_port_free() {
  local addr="$1" began="$SECONDS" next="$WAIT_PROGRESS" waited rc
  while :; do
    rc=0
    curl -s -o /dev/null --max-time 2 "http://$addr/healthz" > /dev/null 2>&1 || rc=$?
    if [ "$rc" = 7 ]; then
      return 0
    fi
    waited=$((SECONDS - began))
    if [ "$waited" -ge "$WAIT_LIMIT" ]; then
      STOPPED=0 # a process still holds the address, so the "stopped" line would be false
      die "something still answers on $addr ${waited}s after launchd let go of the pool: the old pool may still be finishing its jobs. No installed file was changed, but nothing restarts the pool once it exits. Check 'lsof -iTCP@$addr -sTCP:LISTEN' and $LOG_DIR/shuntman.log, then run this script again"
    fi
    if [ "$waited" -ge "$next" ]; then
      say "still waiting for the old pool to release $addr (${waited}s)"
      next=$((next + WAIT_PROGRESS))
    fi
    sleep "$WAIT_POLL"
  done
}

# bootstrap_agent loads the agent. A short retry covers launchd still tearing
# the old job down after it stopped being visible.
bootstrap_agent() {
  local attempt=0
  until launchctl bootstrap "$DOMAIN" "$PLIST"; do
    attempt=$((attempt + 1))
    if [ "$attempt" -ge 5 ]; then
      die "launchctl bootstrap $DOMAIN $PLIST failed"
    fi
    sleep "$WAIT_POLL"
  done
}

# health_addr prints the address the pool serves /healthz on, as the given
# pool binary reports it.
health_addr() {
  local addr
  addr="$("$1" print-defaults 2> /dev/null | sed -n 's/.*"health_addr":"\([^"]*\)".*/\1/p')"
  [ -n "$addr" ] || die "cannot read the health address from '$1 print-defaults'"
  printf '%s' "$addr"
}

# log_size prints the size of the pool's log, so that what the new pool
# writes can be told from what earlier runs wrote.
log_size() {
  if [ -f "$LOG_DIR/shuntman.log" ]; then
    wc -c < "$LOG_DIR/shuntman.log" | tr -d ' '
  else
    printf '0'
  fi
}

# terminal_since prints the first "terminal:" line the pool logged after byte
# offset $1 (on Linux, in invocation $1), if any. The pool logs it as its message (msg="terminal: ..."); a
# value such as a job's name that merely contains "terminal: " is not one.
terminal_since() {
  if [ "$OS" = Linux ]; then
    log_since "$1" | grep -m 1 'msg="terminal: ' || true
    return 0
  fi
  [ -f "$LOG_DIR/shuntman.log" ] || return 0
  tail -c +"$(($1 + 1))" "$LOG_DIR/shuntman.log" | grep -m 1 'msg="terminal: ' || true
}

# wait_new_pool waits until /healthz reports the version just installed, with
# a 200. An answer from another version means an old pool still holds the
# address; a "terminal:" line in the log since the load means the new pool gave
# up (it exits 0, so launchd does not restart it). Either way the installer says
# so and restarts the agent once with launchctl kickstart -k. A first start
# downloads the runner and builds images, so a slow answer is not a failure.
wait_new_pool() {
  local addr="$1" want="$2" mark="$3" kicked=0 body got code problem logs="$LOG_DIR/shuntman.log" kick="launchctl kickstart -k $DOMAIN/$LABEL" what=agent
  if [ "$OS" = Linux ]; then
    logs="journalctl -u $SERVICE"
    kick="sudo systemctl restart $SERVICE"
    what=pool
  fi
  for _ in $(seq 1 30); do
    got="" code=""
    if body="$(curl -sS --max-time 2 -w '\n%{http_code}' "http://$addr/healthz" 2> /dev/null)"; then
      code="${body##*$'\n'}"
      got="$(printf '%s' "$body" | sed -n 's/.*"version":"\([^"]*\)".*/\1/p')"
    fi
    # The pool binds the port first and answers 503 until it has read Docker,
    # got a token from gh and built the runner image, so only a 200 says it got
    # past the checks that stop it with exit 0.
    if [ "$got" = "$want" ] && [ "$code" = 200 ]; then
      say "the pool $want answers on http://$addr/healthz"
      return 0
    fi
    problem=""
    if [ -n "$got" ] && [ "$got" != "$want" ]; then
      problem="http://$addr/healthz reports version $got, not $want: an old pool still answers there"
    elif [ -z "$got" ]; then
      problem="$(terminal_since "$mark")"
      [ -z "$problem" ] || problem="the new pool stopped at once: $problem"
    fi
    if [ -n "$problem" ]; then
      if [ "$kicked" = 1 ]; then
        warn "WARNING: $problem, even after a restart. The new pool is not serving; read $logs, stop whatever holds $addr, then run: $kick"
        return 1
      fi
      warn "WARNING: $problem. Restarting the $what once: $kick"
      if [ "$OS" = Linux ]; then
        sudo systemctl restart "$SERVICE" || warn "systemctl restart failed"
        mark="$(unit_invocation)"
      else
        mark="$(log_size)"
        launchctl kickstart -k "$DOMAIN/$LABEL" || warn "launchctl kickstart failed"
      fi
      kicked=1
    fi
    sleep "$HEALTH_POLL"
  done
  if [ "$got" = "$want" ]; then
    warn "the pool $want runs and is still getting ready (Docker, the gh login, the runner image; http://$addr/healthz answers HTTP $code): $BIN status shows its progress, and $logs the details"
  else
    warn "the pool does not answer on http://$addr/healthz yet; read $logs"
  fi
}

# settings_in_use prints the settings file the installed pool reads,
# resolved as the pool does: SETTINGS_XDG when it exists, else SETTINGS_MAC
# when it exists, else nothing. A dangling symlink does not exist (stat fails),
# so a dangling SETTINGS_XDG leaves the pool reading SETTINGS_MAC.
settings_in_use() {
  if [ -e "$SETTINGS_XDG" ]; then
    printf '%s' "$SETTINGS_XDG"
  elif [ -n "$SETTINGS_MAC" ] && [ -e "$SETTINGS_MAC" ]; then
    printf '%s' "$SETTINGS_MAC"
  fi
}

# warn_foreign_xdg says that a shell's XDG_CONFIG_HOME other than ~/.config is
# not where the installed pool looks for its settings: the pool does not
# inherit the shell's environment. It matters only when a settings file sits
# under that XDG_CONFIG_HOME, which the installed pool never reads.
warn_foreign_xdg() {
  local xdg="${XDG_CONFIG_HOME:-}"
  case "$xdg" in
    /*) ;;
    *) return 0 ;;
  esac
  xdg="${xdg%/}"
  [ "$xdg" != "$HOME/.config" ] || return 0
  if [ -e "$xdg/shuntman/config.toml" ]; then
    warn "XDG_CONFIG_HOME is set in this shell, but the installed pool does not inherit the shell's environment: the installed pool reads its settings from $SETTINGS_XDG, not $xdg/shuntman/config.toml"
  fi
}

install_pool() {
  check_prerequisites
  warn_foreign_xdg
  fetch
  local addr
  addr="$(health_addr "$TMP/x/shuntman")"
  # Everything that can fail without touching the running pool comes first:
  # the new binary and the checked plist are staged beside the old files. After
  # the unload only two renames and the load remain.
  act "stage the binary as $BIN.new" stage_binary
  if [ "$OS" = Linux ]; then
    install_unit "$addr"
    return
  fi
  act "render the launchd agent as $PLIST.new (logs in $LOG_DIR) and check it with plutil" stage_plist
  if [ "$DRY" != 1 ]; then
    STOPPED=1
  fi
  act "stop a running pool, if any: kill -TERM <the pid launchctl print reports>, then wait until it has exited (it finishes its jobs first, up to $STOP_MINUTES minutes; gives up after $WAIT_LIMIT s and changes nothing)" stop_pool
  act "unload the agent: launchctl bootout $DOMAIN/$LABEL" bootout_agent
  act "wait until launchd no longer lists it (gives up after $WAIT_LIMIT s)" wait_gone
  act "wait until nothing answers on $addr (gives up after $WAIT_LIMIT s)" wait_port_free "$addr"
  act "replace $BIN and $PLIST with the staged files" commit_staged
  local mark
  mark="$(log_size)"
  act "load the agent: launchctl bootstrap $DOMAIN $PLIST" bootstrap_agent
  STOPPED=0
  if [ "$DRY" = 1 ]; then
    say "would: wait for http://$addr/healthz to report $NEW_VERSION"
  else
    wait_new_pool "$addr" "$NEW_VERSION" "$mark"
  fi
}

# systemd: the unit, its stop and its start. systemd honours the unit's
# TimeoutStopSec, so, unlike launchd, it is trusted with the drain.

# unit_escape makes a value safe in a unit (systemd reads % as a specifier)
# and as the replacement text of a sed s||| command.
unit_escape() {
  printf '%s' "$1" | sed -e 's/%/%%/g' -e 's/[\\|&]/\\&/g'
}

# check_unit_values refuses a value the unit cannot hold. No adversary: the
# values are the installer's own (its user, its home, the PATH it found gh in).
# It keeps systemd from reading them as something else: whitespace splits
# ExecStart and Environment, a quote or a backslash is unquoted, and ExecStart
# expands $VAR.
check_unit_values() {
  local v
  for v in "$ME" "$BIN" "$UNIT_PATH"; do
    case "$v" in
      *[[:space:]\"\'\\\$]*) die "'$v' cannot be written in a systemd unit (it holds whitespace, a quote, a backslash or a \$); nothing was changed" ;;
    esac
  done
}

# render_unit prints the unit. Adversary: a process of the installing user
# without sudo, which could rewrite a staged unit file during the drain (up to
# STOP_MINUTES) so that root installs a unit of its choosing, one with User=root
# say. Anchor: the bytes go from the template read into memory before the drain,
# through sed, to sudo tee; no user-writable file holds them between the render
# and the install.
render_unit() {
  printf '%s\n' "$UNIT_TMPL" | sed -e "s|@USER@|$(unit_escape "$ME")|g" \
    -e "s|@BIN@|$(unit_escape "$BIN")|g" -e "s|@PATH@|$(unit_escape "$UNIT_PATH")|g"
}

# unit_stop asks systemd to stop the pool and waits until it has, for at most
# WAIT_LIMIT seconds, saying so every WAIT_PROGRESS seconds. The pool drains
# first (up to STOP_MINUTES); systemd does not restart a unit it was told to
# stop. --no-block keeps the wait, and its limit, here.
unit_stop() {
  local began="$SECONDS" next="$WAIT_PROGRESS" waited
  if [ ! -f "$UNIT" ]; then
    say "no pool is installed"
    return 0
  fi
  sudo systemctl stop --no-block "$SERVICE"
  while :; do
    case "$(systemctl is-active "$SERVICE" 2> /dev/null || true)" in
      active | activating | deactivating | reloading | refreshing) ;;
      *) break ;;
    esac
    waited=$((SECONDS - began))
    if [ "$waited" -ge "$WAIT_LIMIT" ]; then
      STOPPED=0 # the message below says what runs
      die "the pool is still finishing its jobs ${waited}s after it was asked to stop. Nothing was replaced or removed. systemd keeps draining it and does not restart it after (workflows fall back to hosted runners). Run this script again once 'systemctl is-active $SERVICE' no longer says deactivating"
    fi
    if [ "$waited" -ge "$next" ]; then
      say "still waiting for the pool to finish its jobs and exit (${waited}s)"
      next=$((next + WAIT_PROGRESS))
    fi
    sleep "$WAIT_POLL"
  done
  say "the pool has stopped"
}

commit_unit() {
  mv -f "$BIN.new" "$BIN"
  sudo install -m 0644 /dev/null "$UNIT"
  render_unit | sudo tee "$UNIT" > /dev/null
}

start_unit() {
  sudo systemctl daemon-reload
  sudo systemctl enable --now "$SERVICE"
}

remove_unit() {
  [ -f "$UNIT" ] || return 0
  sudo systemctl disable "$SERVICE"
  sudo rm -f "$UNIT"
  sudo systemctl daemon-reload
}

# choose_journal decides once whether log_since reads the journal with sudo:
# only when a read without it is refused, a non-zero exit, which is what
# journalctl -q gives when it can open no journal file; never because it
# printed nothing (an empty log is the normal state while the installer
# polls). With journald's SplitMode=uid a user may read the lines of a unit
# that runs as that user.
JOURNAL_SUDO=0
choose_journal() {
  if ! journalctl -q -u "$SERVICE" -o cat -n 0 > /dev/null 2>&1; then
    JOURNAL_SUDO=1
  fi
}

# unit_invocation prints the ID of the pool's current run. systemctl start and
# restart return once the new run has begun, so read after them it names that
# run, never the one before.
unit_invocation() {
  systemctl show -p InvocationID --value "$SERVICE" 2> /dev/null || true
}

# log_since ID prints the journal lines of the pool's run ID. A time mark
# would not do: --since has one-second resolution, so a restart in the second
# the first run logged its terminal line would read that line again.
log_since() {
  [ -n "$1" ] || return 0
  if [ "$JOURNAL_SUDO" = 1 ]; then
    sudo journalctl -q -o cat "_SYSTEMD_INVOCATION_ID=$1" 2> /dev/null || true
  else
    journalctl -q -o cat "_SYSTEMD_INVOCATION_ID=$1" 2> /dev/null || true
  fi
}

install_unit() {
  local addr="$1" mark
  check_unit_values
  say "the steps below run sudo for systemctl, install, tee and, if the journal needs it, journalctl"
  if [ "$DRY" != 1 ]; then
    STOPPED=1
  fi
  act "stop a running pool, if any: sudo systemctl stop --no-block $SERVICE, then wait until systemctl is-active $SERVICE no longer says deactivating (it finishes its jobs first, up to $STOP_MINUTES minutes; gives up after $WAIT_LIMIT s and changes nothing)" unit_stop
  act "renew sudo's credentials, which a long drain can outlast: sudo true" sudo true
  act "replace $BIN with the staged binary and write the unit (User=$ME), rendered in memory: sudo install -m 0644 /dev/null $UNIT, then sudo tee $UNIT" commit_unit
  act "load and start the unit: sudo systemctl daemon-reload, then sudo systemctl enable --now $SERVICE" start_unit
  STOPPED=0
  if [ "$DRY" = 1 ]; then
    say "would: wait for http://$addr/healthz to report $NEW_VERSION, reading the lines of the pool's run (systemctl show -p InvocationID --value $SERVICE) with journalctl -q -o cat _SYSTEMD_INVOCATION_ID=<id>, or sudo journalctl -q -o cat _SYSTEMD_INVOCATION_ID=<id> if that read is refused, and restart a pool that stops at once: sudo systemctl restart $SERVICE"
  else
    mark="$(unit_invocation)"
    choose_journal
    wait_new_pool "$addr" "$NEW_VERSION" "$mark"
  fi
  if [ "$WSL" = 1 ]; then
    say "WSL stops an idle distro after 15 s even while systemd services run. To keep the pool serving, set instanceIdleTimeout=-1 under [general] in %UserProfile%\\.wslconfig (it applies to every distro), and start the distro at Windows start-up, for example with a scheduled task running wsl.exe -d ${WSL_DISTRO_NAME:-<distro>} --exec /bin/true"
    say "When Windows sleeps, the WSL VM stops with it: the heartbeat goes stale within 5 minutes and the route job falls back to the hosted label"
  fi
}

forget_heartbeats() {
  if ! "$BIN" forget; then
    warn "could not delete the heartbeat variables; they go stale within five minutes and workflows then use hosted runners"
  fi
}

remove_files() {
  rm -f "$PLIST" "$BIN" "$BIN.new"
  rmdir "$BIN_DIR" "$SUPPORT_DIR" 2> /dev/null || true
}

# uninstall_pool stops the pool first and waits until its process has exited
# and launchd has let go of it: the heartbeat dies with the process, so only
# then does deleting the variables stick.
uninstall_pool() {
  if [ "$OS" = Linux ]; then
    check_unit_owner
    act "stop the pool, if it runs: sudo systemctl stop --no-block $SERVICE, then wait until systemctl is-active $SERVICE no longer says deactivating (it finishes its jobs first, up to $STOP_MINUTES minutes; gives up after $WAIT_LIMIT s and changes nothing)" unit_stop
    act "disable and remove the unit: sudo systemctl disable $SERVICE, sudo rm -f $UNIT, sudo systemctl daemon-reload" remove_unit
    uninstall_tail "this machine's" "$BIN" "the cache in $HOME/.cache/shuntman and the pool's lines in the journal"
    return
  fi
  act "stop the pool, if it runs: kill -TERM <the pid launchctl print reports>, then wait until it has exited (it finishes its jobs first, up to $STOP_MINUTES minutes; gives up after $WAIT_LIMIT s and changes nothing)" stop_pool
  act "unload the agent: launchctl bootout $DOMAIN/$LABEL" bootout_agent
  act "wait until launchd no longer lists it (gives up after $WAIT_LIMIT s)" wait_gone
  uninstall_tail "this Mac's" "$PLIST and $BIN" "logs in $LOG_DIR and the cache in $HOME/Library/Caches/shuntman"
}

# uninstall_tail WHOSE REMOVED KEPT forgets the heartbeats while the binary is
# there, removes the files, and names what it leaves.
uninstall_tail() {
  if [ -x "$BIN" ]; then
    act "delete $1 heartbeat variables ($BIN forget)" forget_heartbeats
  else
    warn "no binary at $BIN; skipping the heartbeat cleanup (the variables go stale within five minutes)"
  fi
  act "remove $2" remove_files
  say "left in place: $3"
  local p
  p="$(settings_in_use)"
  if [ -n "$p" ]; then
    say "kept $p: your settings; delete it yourself if you no longer want it"
  fi
}

main() {
  parse_args "$@"
  if [ "$UNINSTALL" = 1 ]; then
    uninstall_pool
  else
    install_pool
  fi
}

main "$@"
