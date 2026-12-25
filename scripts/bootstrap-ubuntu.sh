#!/usr/bin/env bash
# Idempotent bootstrap script for fresh Ubuntu (desktop/server/WSL) hosts.
# No "curl | bash" is used anywhere: GitHub Releases are verified with SHA-256
# and optional NodeSource APT setup imports the GPG key directly.
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd -- "$SCRIPT_DIR/.." && pwd)"
BINARY="$REPO_DIR/installer/dotfiles-install"
GH_REPO="MattyOstrowsky/Dotfiles"

PROFILE=""
DRY_RUN=false
UPGRADE=false
FORCE_BUILD=false
SET_SHELL=false
SETUP_NODE24=false
SETUP_WSL_LINKS=false

usage() {
  cat <<'EOF'
Usage: scripts/bootstrap-ubuntu.sh [OPTIONS]

Idempotent bootstrap for Ubuntu (and Ubuntu on WSL) using the Dotfiles Go installer.

Options:
  --profile <path>  Path to a YAML/JSON profile
                    Default on WSL:    installer/examples/wsl.yaml
                    Default on Ubuntu: installer/examples/workstation.yaml (with --install)
  --dry-run         Plan only; do not modify files, packages, shell, or symlinks
  --upgrade         Upgrade existing upstream release binaries when SHA-256 differs
  --build           Force local Go build ('make build') instead of GitHub Releases
  --shell           Set login shell to fish via chsh (idempotent)
  --node24          Configure NodeSource Node.js 24 LTS APT repo (no curl | bash)
  --wsl-links       Symlink ~/.aws and ~/.azure to Windows profile if present on WSL
  -h, --help        Show this help and exit

Examples:
  ./scripts/bootstrap-ubuntu.sh --dry-run
  ./scripts/bootstrap-ubuntu.sh --node24 --shell
  ./scripts/bootstrap-ubuntu.sh --upgrade --wsl-links
  ./scripts/bootstrap-ubuntu.sh --profile installer/examples/vps.yaml --dry-run
EOF
}

log() {
  printf '[bootstrap] %s\n' "$*"
}

warn() {
  printf '[bootstrap] WARN: %s\n' "$*" >&2
}

die() {
  printf '[bootstrap] ERROR: %s\n' "$*" >&2
  exit 1
}

is_wsl() {
  if [[ -n "${WSL_DISTRO_NAME:-}" ]]; then
    return 0
  fi
  if [[ -r /proc/version ]] && grep -qi microsoft /proc/version; then
    return 0
  fi
  return 1
}

detect_arch() {
  case "$(uname -m)" in
    x86_64|amd64)  printf 'amd64\n' ;;
    aarch64|arm64) printf 'arm64\n' ;;
    *) die "Unsupported CPU architecture: $(uname -m)" ;;
  esac
}

run_sudo() {
  if [[ "${EUID:-$(id -u)}" -eq 0 ]]; then
    "$@"
  else
    sudo "$@"
  fi
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --profile)
        [[ $# -ge 2 ]] || die "--profile requires a path argument"
        PROFILE="$2"
        shift 2
        ;;
      --profile=*)
        PROFILE="${1#--profile=}"
        [[ -n "$PROFILE" ]] || die "--profile requires a non-empty path"
        shift
        ;;
      --dry-run)
        DRY_RUN=true
        shift
        ;;
      --upgrade)
        UPGRADE=true
        shift
        ;;
      --build)
        FORCE_BUILD=true
        shift
        ;;
      --shell)
        SET_SHELL=true
        shift
        ;;
      --node24)
        SETUP_NODE24=true
        shift
        ;;
      --wsl-links)
        SETUP_WSL_LINKS=true
        shift
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        die "Unknown option: $1 (use --help for usage)"
        ;;
    esac
  done
}

# Configure NodeSource Node.js 24 LTS repository using DEB822 + signed-by keyring.
setup_node24() {
  local keyring="/usr/share/keyrings/nodesource.gpg"
  local sources="/etc/apt/sources.list.d/nodesource.sources"
  local deb_arch
  deb_arch="$(dpkg --print-architecture)"

  if [[ -f "$keyring" && -f "$sources" ]] \
     && grep -q "deb.nodesource.com/node_24.x" "$sources" \
     && command -v node >/dev/null 2>&1 \
     && [[ "$(node -v 2>/dev/null || true)" == v24.* ]]; then
    log "NodeSource 24 LTS is already configured ($(node -v))"
    return 0
  fi

  if [[ "$DRY_RUN" == true ]]; then
    log "[dry-run] Would configure NodeSource 24 LTS APT repository ($sources) and install nodejs"
    return 0
  fi

  local need_pkgs=()
  command -v curl >/dev/null 2>&1 || need_pkgs+=(curl)
  command -v gpg >/dev/null 2>&1 || need_pkgs+=(gnupg)
  [[ -d /etc/ssl/certs ]] || need_pkgs+=(ca-certificates)
  if [[ ${#need_pkgs[@]} -gt 0 ]]; then
    log "Installing prerequisites for NodeSource keyring: ${need_pkgs[*]}"
    run_sudo apt-get update
    run_sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${need_pkgs[@]}"
  fi

  local tmp_dir
  tmp_dir="$(mktemp -d)"
  trap 'rm -rf "$tmp_dir"' RETURN

  log "Fetching NodeSource GPG key (without curl | bash)"
  curl -fsSL "https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key" -o "$tmp_dir/nodesource.asc"
  gpg --dearmor < "$tmp_dir/nodesource.asc" > "$tmp_dir/nodesource.gpg"
  run_sudo install -d -m 0755 /usr/share/keyrings
  run_sudo install -m 0644 "$tmp_dir/nodesource.gpg" "$keyring"

  cat > "$tmp_dir/nodesource.sources" <<EOF
Types: deb
URIs: https://deb.nodesource.com/node_24.x
Suites: nodistro
Components: main
Architectures: ${deb_arch}
Signed-By: ${keyring}
EOF
  run_sudo install -m 0644 "$tmp_dir/nodesource.sources" "$sources"

  log "Installing Node.js 24 LTS from NodeSource"
  run_sudo apt-get update
  run_sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends nodejs
}

# Attempt to download and SHA-256 verify the latest release binary from GitHub.
download_release_binary() {
  local arch="$1"
  local asset="dotfiles-install-linux-${arch}"
  local base_url="https://github.com/${GH_REPO}/releases/latest/download"

  if ! command -v curl >/dev/null 2>&1 || ! command -v sha256sum >/dev/null 2>&1; then
    warn "curl or sha256sum not available; skipping GitHub Release download"
    return 1
  fi

  local tmp_dir
  tmp_dir="$(mktemp -d)"
  trap 'rm -rf "$tmp_dir"' RETURN

  log "Trying to download ${asset} and SHA256SUMS from GitHub Releases (${GH_REPO})..."
  if ! curl -fsSL "${base_url}/SHA256SUMS" -o "$tmp_dir/SHA256SUMS"; then
    warn "Could not download SHA256SUMS from latest GitHub Release"
    return 1
  fi
  if ! curl -fsSL "${base_url}/${asset}" -o "$tmp_dir/${asset}"; then
    warn "Could not download ${asset} from latest GitHub Release"
    return 1
  fi

  if ! grep -E "^[0-9a-fA-F]{64}[[:space:]]+\*?${asset}$" "$tmp_dir/SHA256SUMS" > "$tmp_dir/expected.sha256"; then
    warn "SHA256SUMS does not contain a valid checksum entry for ${asset}"
    return 1
  fi

  if ! (cd "$tmp_dir" && sha256sum -c expected.sha256 >/dev/null); then
    die "SHA-256 verification FAILED for ${asset}"
  fi

  install -m 0755 "$tmp_dir/${asset}" "$BINARY"
  log "Installed verified release binary to $BINARY ($("$BINARY" --version 2>/dev/null || printf 'unknown'))"
  return 0
}

# Build installer locally via 'make build', installing golang-go/make via apt if needed.
build_local_binary() {
  local missing_pkgs=()
  command -v go >/dev/null 2>&1 || missing_pkgs+=(golang-go)
  command -v make >/dev/null 2>&1 || missing_pkgs+=(make)

  if [[ "$DRY_RUN" == true ]]; then
    if [[ ${#missing_pkgs[@]} -gt 0 ]]; then
      log "[dry-run] Would install missing build packages via apt-get: ${missing_pkgs[*]}"
    fi
    log "[dry-run] Would build installer locally with: make -C \"$REPO_DIR\" build"
    return 0
  fi

  if [[ ${#missing_pkgs[@]} -gt 0 ]]; then
    log "Installing build dependencies via apt-get: ${missing_pkgs[*]}"
    run_sudo apt-get update
    run_sudo DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${missing_pkgs[@]}"
  fi

  log "Building dotfiles-install locally..."
  make -C "$REPO_DIR" build
}

ensure_binary() {
  local arch
  arch="$(detect_arch)"

  if [[ "$FORCE_BUILD" == false && -x "$BINARY" ]]; then
    log "Using existing installer binary: $BINARY ($("$BINARY" --version 2>/dev/null || printf 'unknown'))"
    return 0
  fi

  if [[ "$FORCE_BUILD" == false ]]; then
    if [[ "$DRY_RUN" == true ]]; then
      log "[dry-run] Binary $BINARY not found; would download dotfiles-install-linux-${arch} + SHA256SUMS from GitHub Releases (fallback: local 'make build')"
      return 1
    fi
    if download_release_binary "$arch"; then
      return 0
    fi
    log "Falling back to local Go build..."
  fi

  build_local_binary
  [[ -x "$BINARY" ]]
}

configure_fish_shell() {
  local fish_bin current_shell
  fish_bin="$(command -v fish || true)"
  current_shell="$(getent passwd "$USER" | cut -d: -f7 || true)"

  if [[ -n "$fish_bin" && "$current_shell" == "$fish_bin" ]]; then
    log "Login shell is already $fish_bin"
    return 0
  fi

  if [[ "$DRY_RUN" == true ]]; then
    log "[dry-run] Would set login shell for $USER to ${fish_bin:-fish} via chsh -s"
    return 0
  fi

  if [[ -z "$fish_bin" ]]; then
    warn "fish is not installed; skipping --shell"
    return 0
  fi

  if ! grep -Fxq "$fish_bin" /etc/shells; then
    log "Adding $fish_bin to /etc/shells"
    printf '%s\n' "$fish_bin" | run_sudo tee -a /etc/shells >/dev/null
  fi

  log "Changing login shell for $USER to $fish_bin"
  chsh -s "$fish_bin"
}

setup_wsl_links() {
  if ! is_wsl; then
    warn "--wsl-links requested on non-WSL host; skipping"
    return 0
  fi

  local cmd_exe wslpath_bin win_profile_raw win_home=""
  cmd_exe="$(command -v cmd.exe || printf '/mnt/c/Windows/System32/cmd.exe')"
  wslpath_bin="$(command -v wslpath || printf '/usr/bin/wslpath')"

  if [[ -x "$cmd_exe" && -x "$wslpath_bin" ]]; then
    win_profile_raw="$("$cmd_exe" /c "echo %USERPROFILE%" 2>/dev/null | tr -d '\r\n' || true)"
    if [[ -n "$win_profile_raw" && "$win_profile_raw" != "%USERPROFILE%" ]]; then
      win_home="$("$wslpath_bin" -u "$win_profile_raw" 2>/dev/null || true)"
    fi
  fi

  if [[ -z "$win_home" && -d "/mnt/c/Users/${USER}" ]]; then
    win_home="/mnt/c/Users/${USER}"
  fi

  if [[ -z "$win_home" || ! -d "$win_home" ]]; then
    warn "Could not resolve Windows profile directory for --wsl-links; skipping"
    return 0
  fi

  local name src dst
  for name in .aws .azure; do
    src="${win_home}/${name}"
    dst="${HOME}/${name}"
    if [[ ! -e "$src" ]]; then
      log "Windows directory not found, skipping symlink: $src"
      continue
    fi
    if [[ -L "$dst" ]] && [[ "$(readlink -f "$dst" 2>/dev/null || true)" == "$(readlink -f "$src" 2>/dev/null || true)" ]]; then
      log "WSL symlink already in place: $dst -> $src"
      continue
    fi
    if [[ -e "$dst" || -L "$dst" ]]; then
      log "Local $dst already exists; keeping it untouched"
      continue
    fi
    if [[ "$DRY_RUN" == true ]]; then
      log "[dry-run] Would symlink $dst -> $src"
    else
      ln -s "$src" "$dst"
      log "Created WSL symlink: $dst -> $src"
    fi
  done
}

print_post_checklist() {
  cat <<'EOF'

Post-bootstrap checklist (intentionally kept outside dotfiles-install):
  1. Local Git identity (~/.gitconfig):
       git config --global user.name "Your Name"
       git config --global user.email "you@example.com"
  2. GitHub CLI authentication:
       gh auth login
  3. AI CLIs (managed independently):
       agy, claude, paseo, t3
  4. User systemd services (if used on this host):
       systemctl --user list-unit-files --state=enabled
EOF
}

main() {
  parse_args "$@"

  if [[ -r /etc/os-release ]]; then
    # shellcheck disable=SC1091
    . /etc/os-release
    if [[ "${ID:-}" != "ubuntu" && "${ID_LIKE:-}" != *ubuntu* && "${ID_LIKE:-}" != *debian* ]]; then
      warn "Detected distribution '${ID:-unknown}' (this script is designed for Ubuntu/Debian)"
    fi
  fi

  local extra_flags=()
  if [[ -z "$PROFILE" ]]; then
    if is_wsl; then
      PROFILE="$REPO_DIR/installer/examples/wsl.yaml"
      log "Detected WSL environment; using default profile: $PROFILE"
    else
      PROFILE="$REPO_DIR/installer/examples/workstation.yaml"
      extra_flags+=(--install)
      log "Detected Ubuntu/Linux environment; using default profile: $PROFILE (with --install)"
    fi
  else
    log "Using requested profile: $PROFILE"
  fi

  [[ -f "$PROFILE" ]] || die "Profile not found: $PROFILE"

  if [[ "$SETUP_NODE24" == true ]]; then
    setup_node24
  fi

  local have_binary=true
  if ! ensure_binary; then
    have_binary=false
  fi

  local installer_args=(--profile "$PROFILE" --repo "$REPO_DIR")
  if [[ ${#extra_flags[@]} -gt 0 ]]; then
    installer_args+=("${extra_flags[@]}")
  fi
  if [[ "$UPGRADE" == true ]]; then
    installer_args+=(--upgrade)
  fi
  if [[ "$DRY_RUN" == true ]]; then
    installer_args+=(--dry-run)
  else
    installer_args+=(--yes)
  fi

  if [[ "$have_binary" == true ]]; then
    log "Running: $BINARY ${installer_args[*]}"
    "$BINARY" "${installer_args[@]}"
  else
    log "[dry-run] Would run: $BINARY ${installer_args[*]}"
  fi

  if [[ "$SET_SHELL" == true ]]; then
    configure_fish_shell
  fi

  if [[ "$SETUP_WSL_LINKS" == true ]]; then
    setup_wsl_links
  fi

  print_post_checklist
}

main "$@"
