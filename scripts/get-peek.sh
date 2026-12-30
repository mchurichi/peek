#!/bin/sh

set -eu

OWNER="mchurichi"
REPO="peek"
BIN_NAME="peek"
DEFAULT_INSTALL_DIR="${HOME}/.local/bin"

MODE=""
VERSION=""
INSTALL_DIR="${DEFAULT_INSTALL_DIR}"
INSTALL_DIR_SET=0
USE_SYSTEM=0
PURGE_ALL=0
FORCE_PURGE=0
USE_SUDO=0
TMP_DIR=""

log() {
  printf '%s\n' "$*"
}

fail() {
  printf 'Error: %s\n' "$*" >&2
  exit 1
}

usage() {
  cat <<'EOF'
Peek installer (Linux)

Usage:
  get-peek.sh [install|uninstall] [options]

Commands:
  install            Install peek
  uninstall          Remove peek from install directory

Options:
  --version <vX.Y.Z>   Install a specific version (default: latest release)
  --install-dir <dir>  Install directory (default: ~/.local/bin)
  --system             Install to /usr/local/bin
  --purge              With uninstall: remove ~/.peek/segments and ~/.peek/config.toml only
  --force              With uninstall --purge: skip confirmation prompt
  -h, --help           Show help

Examples:
  curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- install
  curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- install --version v0.1.0
  curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- install --system
  curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- uninstall
  curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- uninstall --purge
  curl -fsSL https://raw.githubusercontent.com/mchurichi/peek/main/scripts/get-peek.sh | sh -s -- uninstall --purge --force
EOF
}

cleanup() {
  if [ -n "${TMP_DIR}" ] && [ -d "${TMP_DIR}" ]; then
    rm -rf "${TMP_DIR}"
  fi
}

trap cleanup EXIT INT TERM

normalize_version() {
  value="$1"
  case "${value}" in
    v*) printf '%s' "${value}" ;;
    *) printf 'v%s' "${value}" ;;
  esac
}

asset_version() {
  version_tag="$1"
  printf '%s' "${version_tag#v}"
}

is_linux() {
  os="$(uname -s 2>/dev/null || true)"
  [ "${os}" = "Linux" ]
}

detect_arch() {
  machine="$(uname -m 2>/dev/null || true)"
  case "${machine}" in
    x86_64|amd64) printf '%s' "amd64" ;;
    aarch64|arm64) printf '%s' "arm64" ;;
    *)
      fail "unsupported architecture '${machine}'. Supported: x86_64/amd64, aarch64/arm64"
      ;;
  esac
}

pick_downloader() {
  if command -v curl >/dev/null 2>&1; then
    printf '%s' "curl"
    return
  fi

  if command -v wget >/dev/null 2>&1; then
    printf '%s' "wget"
    return
  fi

  fail "missing downloader. Install curl or wget."
}

download_to_file() {
  downloader="$1"
  url="$2"
  output="$3"

  if [ "${downloader}" = "curl" ]; then
    curl -fsSL "${url}" -o "${output}"
  else
    wget -qO "${output}" "${url}"
  fi
}

download_to_stdout() {
  downloader="$1"
  url="$2"

  if [ "${downloader}" = "curl" ]; then
    curl -fsSL "${url}"
  else
    wget -qO- "${url}"
  fi
}

find_latest_version() {
  downloader="$1"
  api_url="https://api.github.com/repos/${OWNER}/${REPO}/releases/latest"
  payload="$(download_to_stdout "${downloader}" "${api_url}")"
  version="$(printf '%s' "${payload}" | tr -d '\n' | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')"

  if [ -z "${version}" ]; then
    fail "could not determine latest version from GitHub API"
  fi

  printf '%s' "${version}"
}

resolve_checksum() {
  checksums_file="$1"
  archive_name="$2"
  awk -v target="${archive_name}" '
    $2 == target || $2 == "*" target { print $1; exit }
  ' "${checksums_file}"
}

sha256_of_file() {
  file_path="$1"

  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "${file_path}" | awk '{print $1}'
    return
  fi

  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "${file_path}" | awk '{print $1}'
    return
  fi

  if command -v openssl >/dev/null 2>&1; then
    openssl dgst -sha256 "${file_path}" | awk '{print $NF}'
    return
  fi

  fail "missing checksum tool. Install sha256sum, shasum, or openssl."
}

needs_sudo_for_path() {
  path_check="$1"

  if [ -d "${path_check}" ]; then
    [ -w "${path_check}" ] && return 1
    return 0
  fi

  parent_dir="${path_check}"
  while [ ! -d "${parent_dir}" ]; do
    parent_dir="$(dirname "${parent_dir}")"
  done

  [ -w "${parent_dir}" ] && return 1
  return 0
}

configure_privileges() {
  install_target="$1"
  USE_SUDO=0

  if needs_sudo_for_path "${install_target}"; then
    if command -v sudo >/dev/null 2>&1; then
      USE_SUDO=1
    else
      fail "need elevated privileges for '${install_target}' but sudo is not available"
    fi
  fi
}

run_maybe_sudo() {
  if [ "${USE_SUDO}" -eq 1 ]; then
    sudo "$@"
  else
    "$@"
  fi
}

validate_install_dir() {
  if [ -z "${INSTALL_DIR}" ]; then
    fail "install directory cannot be empty"
  fi
}

confirm_purge() {
  if [ "${FORCE_PURGE}" -eq 1 ]; then
    return 0
  fi

  if [ ! -e /dev/tty ] || ! ( : < /dev/tty ) 2>/dev/null || ! ( : > /dev/tty ) 2>/dev/null; then
    fail "uninstall --purge requires confirmation. Re-run with --force in non-interactive mode."
  fi

  printf 'This will permanently remove %s and %s (legacy/custom stores are kept). Continue? [y/N]: ' "${HOME}/.peek/segments" "${HOME}/.peek/config.toml" > /dev/tty
  read -r response < /dev/tty || fail "unable to read confirmation from terminal"
  case "${response}" in
    y|Y|yes|YES|Yes)
      return 0
      ;;
    *)
      fail "purge cancelled"
      ;;
  esac
}

install_binary() {
  [ -n "${VERSION}" ] || fail "internal error: empty version"

  downloader="$(pick_downloader)"
  arch="$(detect_arch)"

  release_tag="${VERSION}"
  release_asset_version="$(asset_version "${release_tag}")"
  archive_name_primary="${BIN_NAME}_${release_asset_version}_linux_${arch}.tar.gz"
  archive_name_fallback="${BIN_NAME}_${release_tag}_linux_${arch}.tar.gz"
  checksums_name="checksums.txt"
  release_base_url="https://github.com/${OWNER}/${REPO}/releases/download/${release_tag}"

  TMP_DIR="$(mktemp -d)"
  archive_path="${TMP_DIR}/${BIN_NAME}.tar.gz"
  checksums_path="${TMP_DIR}/${checksums_name}"
  downloaded_archive_name=""

  log "Downloading ${checksums_name}..."
  download_to_file "${downloader}" "${release_base_url}/${checksums_name}" "${checksums_path}" || fail "failed to download ${checksums_name}"

  log "Downloading ${archive_name_primary}..."
  if download_to_file "${downloader}" "${release_base_url}/${archive_name_primary}" "${archive_path}"; then
    downloaded_archive_name="${archive_name_primary}"
  else
    log "Primary asset not found, trying ${archive_name_fallback}..."
    if download_to_file "${downloader}" "${release_base_url}/${archive_name_fallback}" "${archive_path}"; then
      downloaded_archive_name="${archive_name_fallback}"
    fi
  fi

  if [ -z "${downloaded_archive_name}" ]; then
    fail "failed to download release archive (tried ${archive_name_primary} and ${archive_name_fallback})"
  fi

  expected_checksum="$(resolve_checksum "${checksums_path}" "${downloaded_archive_name}")"
  [ -n "${expected_checksum}" ] || fail "checksum not found for ${downloaded_archive_name}"

  actual_checksum="$(sha256_of_file "${archive_path}")"
  if [ "${expected_checksum}" != "${actual_checksum}" ]; then
    fail "checksum verification failed for ${downloaded_archive_name}"
  fi
  log "Checksum verified."

  tar -xzf "${archive_path}" -C "${TMP_DIR}" || fail "failed to extract ${downloaded_archive_name}"
  [ -f "${TMP_DIR}/${BIN_NAME}" ] || fail "archive does not contain ${BIN_NAME} binary"

  configure_privileges "${INSTALL_DIR}"
  if [ "${USE_SUDO}" -eq 1 ]; then
    log "Installing with sudo to ${INSTALL_DIR}/${BIN_NAME}"
  else
    log "Installing to ${INSTALL_DIR}/${BIN_NAME}"
  fi

  run_maybe_sudo mkdir -p "${INSTALL_DIR}"

  if command -v install >/dev/null 2>&1; then
    run_maybe_sudo install -m 0755 "${TMP_DIR}/${BIN_NAME}" "${INSTALL_DIR}/${BIN_NAME}"
  else
    run_maybe_sudo cp "${TMP_DIR}/${BIN_NAME}" "${INSTALL_DIR}/${BIN_NAME}"
    run_maybe_sudo chmod 0755 "${INSTALL_DIR}/${BIN_NAME}"
  fi

  log "Installed ${BIN_NAME} ${VERSION} at ${INSTALL_DIR}/${BIN_NAME}"
  log "Run: ${BIN_NAME} version"

  case ":${PATH}:" in
    *:"${INSTALL_DIR}":*)
      ;;
    *)
      log "Note: ${INSTALL_DIR} is not currently on PATH."
      log "Add this to your shell profile:"
      log "  export PATH=\"${INSTALL_DIR}:\$PATH\""
      ;;
  esac
}

# Purge only recognised default segment data. Foreign files or a symlink at
# the default path are intentionally retained rather than misidentified.
purge_default_segments() (
  segment_dir="$1"
  if [ -L "${segment_dir}" ]; then
    log "Keeping symlinked storage path ${segment_dir}"
    return 0
  fi
  if [ ! -d "${segment_dir}" ]; then
    return 0
  fi
  if [ ! -f "${segment_dir}/SEGMENTS_LOCK" ] || [ -L "${segment_dir}/SEGMENTS_LOCK" ]; then
    rmdir "${segment_dir}" 2>/dev/null || log "Keeping unrecognised storage path ${segment_dir}"
    return 0
  fi
  # The collector takes this same exclusive Linux lock. Keep the descriptor
  # open throughout validation and deletion; never purge an active store.
  command -v flock >/dev/null 2>&1 || fail "cannot safely purge storage without flock; install it and retry"
  exec 9<"${segment_dir}/SEGMENTS_LOCK" || fail "cannot open the segment storage lock"
  flock -n -x 9 || fail "default segment storage is locked; stop Peek and retry"
  # Another purge may have removed this lock while we were opening it.
  [ ! -L "${segment_dir}/SEGMENTS_LOCK" ] &&
    [ "${segment_dir}/SEGMENTS_LOCK" -ef /proc/self/fd/9 ] ||
    fail "default segment storage changed while locking; retry"
  found_ready=0
  for entry in "${segment_dir}"/* "${segment_dir}"/.[!.]* "${segment_dir}"/..?*; do
    if [ ! -e "${entry}" ] && [ ! -L "${entry}" ]; then
      continue
    fi
    name="${entry##*/}"
    case "${name}" in
      SEGMENTS_LOCK) continue ;;
      gen-*|retired-*)
        generation="${name#gen-}"
        generation="${generation#retired-}"
        if [ "${#generation}" -ne 20 ] || [ ! -d "${entry}" ] || [ -L "${entry}" ]; then
          log "Keeping storage with unrecognised entries at ${segment_dir}"
          return 0
        fi
        case "${generation}" in
          00000000000000000000|*[!0-9]*) log "Keeping storage with unrecognised entries at ${segment_dir}"; return 0 ;;
        esac
        gen_ready=0
        gen_staging=0
        gen_nonempty=0
        for file in "${entry}"/* "${entry}"/.[!.]* "${entry}"/..?*; do
          if [ ! -e "${file}" ] && [ ! -L "${file}" ]; then
            continue
          fi
          if [ ! -f "${file}" ] || [ -L "${file}" ]; then
            log "Keeping storage with unrecognised entries at ${segment_dir}"
            return 0
          fi
          base="${file##*/}"
          case "${base}" in
            READY)
              if ! printf 'PEEK-SEGMENTS-V2\n' | cmp -s - "${file}"; then
                log "Keeping storage with an unrecognised READY marker at ${segment_dir}"
                return 0
              fi
              gen_ready=1
              case "${name}" in gen-*) found_ready=1 ;; esac
              ;;
            READY.tmp)
              if [ -s "${file}" ] && ! printf 'PEEK-SEGMENTS-V2\n' | cmp -s - "${file}"; then
                log "Keeping storage with an unrecognised READY.tmp marker at ${segment_dir}"
                return 0
              fi
              ;;
            STAGING)
              if ! printf 'PEEK-STAGING-V2\n' | cmp -s - "${file}"; then
                log "Keeping storage with unrecognised staging marker at ${segment_dir}"
                return 0
              fi
              gen_staging=1
              ;;
            seg-*.dat)
              segment="${base#seg-}"
              segment="${segment%.dat}"
              if [ "${#segment}" -ne 20 ]; then
                log "Keeping storage with unrecognised entries at ${segment_dir}"
                return 0
              fi
              case "${segment}" in
                00000000000000000000|*[!0-9]*) log "Keeping storage with unrecognised entries at ${segment_dir}"; return 0 ;;
              esac
              if [ -s "${file}" ]; then gen_nonempty=1; fi
              ;;
            *) log "Keeping storage with unrecognised entries at ${segment_dir}"; return 0 ;;
          esac
        done
        case "${name}" in
          gen-*)
            if [ "${gen_nonempty}" -eq 1 ] && [ "${gen_ready}" -eq 0 ] && [ "${gen_staging}" -eq 0 ]; then
              log "Keeping nonempty storage generation without a READY or STAGING marker at ${entry}"
              return 0
            fi
            ;;
        esac
        ;;
      *) log "Keeping storage with unrecognised entries at ${segment_dir}"; return 0 ;;
    esac
  done
  if [ "${found_ready}" -ne 1 ]; then
    log "Keeping storage without a recognised READY marker at ${segment_dir}"
    return 0
  fi
  # Never unlink the lock in the live pathname first: another collector
  # could create a fresh lock and write to that same directory during rm.
  # Move the entire store atomically into a private sibling directory while
  # retaining its lock. Only the moved store may be deleted.
  command -v mountpoint >/dev/null 2>&1 ||
    fail "cannot safely purge without mountpoint"
  for check_path in "${segment_dir}" "${segment_dir}"/gen-* "${segment_dir}"/retired-*; do
    [ -d "${check_path}" ] || continue
    if mountpoint -q -- "${check_path}"; then
      fail "refusing purge of mounted storage at ${check_path}"
    else
      [ "$?" -eq 32 ] || fail "cannot verify mount status of ${check_path}"
    fi
  done
  store_device="$(stat -c %d -- "${segment_dir}")" ||
    fail "cannot identify storage filesystem"
  parent_device="$(stat -c %d -- "${segment_dir%/*}")" ||
    fail "cannot identify parent filesystem"
  [ "${store_device}" = "${parent_device}" ] ||
    fail "cannot safely move storage across filesystems"
  [ ! -L "${segment_dir}/SEGMENTS_LOCK" ] &&
    [ "${segment_dir}/SEGMENTS_LOCK" -ef /proc/self/fd/9 ] ||
    fail "default segment storage changed during validation; retry"
  purge_stage="$(mktemp -d "${segment_dir%/*}/.segments-purge.XXXXXXXXXX")" ||
    fail "cannot create private purge directory"
  if mv --help 2>/dev/null | grep -q -- '--no-copy'; then
    if ! mv --no-copy -T -- "${segment_dir}" "${purge_stage}/store"; then
      rmdir "${purge_stage}" 2>/dev/null || true
      fail "cannot atomically move default storage; original data has not been deleted"
    fi
  elif command -v python3 >/dev/null 2>&1; then
    # Older coreutils mv can fall back to a copy and delete. os.rename
    # instead makes the same atomic rename syscall, without copying.
    if ! python3 -c 'import os, sys; os.rename(sys.argv[1], sys.argv[2])' "${segment_dir}" "${purge_stage}/store"; then
      rmdir "${purge_stage}" 2>/dev/null || true
      fail "cannot atomically move default storage; original data has not been deleted"
    fi
  else
    rmdir "${purge_stage}" 2>/dev/null || true
    fail "safe atomic purge requires mv --no-copy or python3"
  fi
  rm -rf --one-file-system -- "${purge_stage}" ||
    fail "cannot finish deleting moved storage at ${purge_stage}"
)

uninstall_binary() {
  target="${INSTALL_DIR}/${BIN_NAME}"
  configure_privileges "${INSTALL_DIR}"

  if [ "${PURGE_ALL}" -eq 1 ]; then
    # Never descend through a symlinked configuration directory during purge.
    [ ! -L "${HOME}/.peek" ] || fail "refusing purge through a symlinked ~/.peek directory"
    # Confirm purge intent before deleting anything to avoid partial actions.
    confirm_purge
  fi

  if [ -f "${target}" ]; then
    if [ "${USE_SUDO}" -eq 1 ]; then
      log "Removing ${target} with sudo..."
    else
      log "Removing ${target}..."
    fi
    run_maybe_sudo rm -f "${target}"
    log "Removed ${target}"
  else
    log "No binary found at ${target}"
  fi

  if [ "${PURGE_ALL}" -eq 1 ]; then
    peek_dir="${HOME}/.peek"
    if [ -d "${peek_dir}" ]; then
      # Do not delete legacy storage, custom db paths or unrelated files.
      log "Removing default segment data and config from ${peek_dir}..."
      purge_default_segments "${peek_dir}/segments"
      rm -f "${peek_dir}/config.toml"
      rmdir "${peek_dir}" 2>/dev/null || true
      log "Legacy/custom storage and unrelated files were kept."
    else
      log "No directory found at ${peek_dir}"
    fi
  fi
}

if [ "$#" -eq 0 ]; then
  usage
  exit 0
fi

while [ "$#" -gt 0 ]; do
  if [ "$1" = "install" ] || [ "$1" = "uninstall" ]; then
    MODE="$1"
    shift
    continue
  fi

  case "$1" in
    --version)
      shift
      [ "$#" -gt 0 ] || fail "--version requires a value"
      VERSION="$(normalize_version "$1")"
      ;;
    --install-dir)
      shift
      [ "$#" -gt 0 ] || fail "--install-dir requires a value"
      INSTALL_DIR="$1"
      INSTALL_DIR_SET=1
      ;;
    --system)
      USE_SYSTEM=1
      ;;
    --purge)
      PURGE_ALL=1
      ;;
    --force)
      FORCE_PURGE=1
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      fail "unknown option: $1"
      ;;
  esac
  shift
done

if [ -z "${MODE}" ]; then
  fail "missing command. Use: install or uninstall"
fi

if [ "${USE_SYSTEM}" -eq 1 ] && [ "${INSTALL_DIR_SET}" -eq 1 ]; then
  fail "use either --system or --install-dir, not both"
fi

if [ "${USE_SYSTEM}" -eq 1 ]; then
  INSTALL_DIR="/usr/local/bin"
fi

validate_install_dir

if ! is_linux; then
  fail "this installer currently supports Linux only"
fi

if [ "${MODE}" = "install" ]; then
  if [ "${PURGE_ALL}" -eq 1 ] || [ "${FORCE_PURGE}" -eq 1 ]; then
    fail "--purge and --force can only be used with the uninstall command"
  fi

  if [ -z "${VERSION}" ]; then
    VERSION="$(find_latest_version "$(pick_downloader)")"
  fi

  install_binary
  exit 0
fi

if [ -n "${VERSION}" ]; then
  fail "--version is not used with the uninstall command"
fi

if [ "${FORCE_PURGE}" -eq 1 ] && [ "${PURGE_ALL}" -eq 0 ]; then
  fail "--force can only be used with --purge"
fi

uninstall_binary
log "Uninstall complete."
