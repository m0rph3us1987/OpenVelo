#!/usr/bin/env bash
#
# installgo.sh - install a modern Go toolchain for this machine.
#
# Why: the repo's Go modules (components/agent2, components/orchestrator) need
# Go >= 1.24 / 1.25. An old host Go makes `go build` try to download a
# toolchain ("go: downloading go1.24 ... toolchain not available") and the build
# then falls back to Docker. This script installs a real Go toolchain locally.
#
# Default behaviour (no sudo needed):
#   * installs Go into $HOME/.local/go
#   * drops go/gofmt wrappers into $HOME/.local/bin (already first on PATH)
#   * the wrappers ignore an inherited GOROOT pointing at an older install
#   * removes stale `export GOROOT=.../go` / PATH lines from ~/.bashrc so the
#     old installation can no longer shadow the new one
#
# Usage:
#   ./installgo.sh                     # auto-detect required version, user install
#   ./installgo.sh --version 1.26.10   # pin an exact version
#   ./installgo.sh --system            # install into /usr/local/go (uses sudo)
#   ./installgo.sh --check-build       # also rebuild agent2 + orchestrator
#   ./installgo.sh --dry-run           # show what would happen, change nothing
#
set -euo pipefail

REPO_ROOT="${REPO_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}"
MANIFEST_URL="https://go.dev/dl/?mode=json&include=all"
DOWNLOAD_BASE="https://dl.google.com/go"

GO_VERSION="${GO_VERSION:-}"        # exact version, e.g. 1.25.14
REQUIRED_MINOR="${REQUIRED_MINOR:-}" # e.g. 1.25 -> latest 1.25.x
INSTALL_MODE="user"                  # user | system
CHECK_BUILD=0
DRY_RUN=0
ASSUME_YES=0

USER_GO_ROOT="${HOME}/.local/go"
SYSTEM_GO_ROOT="/usr/local/go"

TMPDIR_SCRIPT=""

log()  { printf '\033[1;34m[installgo]\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m[installgo]\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31m[installgo]\033[0m %s\n' "$*" >&2; exit 1; }

cleanup() {
  if [ -n "$TMPDIR_SCRIPT" ]; then rm -rf "$TMPDIR_SCRIPT"; fi
  return 0
}
trap cleanup EXIT

usage() {
  sed -n '2,22p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
  exit 0
}

# ---------------------------------------------------------------- arguments --
while [ $# -gt 0 ]; do
  case "$1" in
    --version)     [ $# -ge 2 ] || die "--version needs a value"
                   GO_VERSION="$2"; shift 2 ;;
    --version=*)   GO_VERSION="${1#*=}"; shift ;;
    --system)      INSTALL_MODE="system"; shift ;;
    --user)        INSTALL_MODE="user"; shift ;;
    --check-build) CHECK_BUILD=1; shift ;;
    --dry-run)     DRY_RUN=1; shift ;;
    -y|--yes)      ASSUME_YES=1; shift ;;
    -h|--help)     usage ;;
    *)             die "unknown option: $1 (try --help)" ;;
  esac
done

command -v curl >/dev/null 2>&1 || die "curl is required"
command -v tar  >/dev/null 2>&1 || die "tar is required"

# ------------------------------------------------------------------ platform --
detect_platform() {
  local os arch
  case "$(uname -s)" in
    Linux)  os=linux ;;
    Darwin) os=darwin ;;
    *) die "unsupported OS: $(uname -s) (this script handles linux and darwin)" ;;
  esac
  case "$(uname -m)" in
    x86_64|amd64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    armv7l) arch=armv6l ;;
    *) die "unsupported architecture: $(uname -m)" ;;
  esac
  printf '%s %s\n' "$os" "$arch"
}

read -r GOOS GOARCH <<<"$(detect_platform)"

# ------------------------------------------------------- required Go version --
# Highest `go` directive across the repo's go.mod files (hidden dirs and
# node_modules are ignored).
detect_required_go() {
  local mods version highest=""
  mods=$(find "$REPO_ROOT" \( -name node_modules -o -name '.*' \) -prune -o -name go.mod -print 2>/dev/null || true)
  [ -n "$mods" ] || return 0
  while IFS= read -r mod; do
    version=$(awk '/^go[[:space:]]+[0-9]/{print $2; exit}' "$mod" 2>/dev/null || true)
    [ -n "$version" ] || continue
    highest=$(printf '%s\n%s\n' "$highest" "$version" | grep -v '^$' | sort -V | tail -1)
  done <<<"$mods"
  printf '%s' "$highest"
}

REPO_GO_VERSION="$(detect_required_go)"
[ -n "$REPO_GO_VERSION" ] || REPO_GO_VERSION="1.25"

# ------------------------------------------------------------- manifest access --
TMPDIR_SCRIPT="$(mktemp -d)"
MANIFEST="$TMPDIR_SCRIPT/manifest.json"

fetch_manifest() {
  log "fetching official release manifest…"
  curl -fsSL --retry 3 --retry-delay 2 "$MANIFEST_URL" -o "$MANIFEST" \
    || die "could not fetch $MANIFEST_URL"
}

manifest_sha256() { # $1 = filename
  python3 - "$MANIFEST" "$1" <<'PY' 2>/dev/null || true
import json, sys
data = json.load(open(sys.argv[1]))
for rel in data:
    for f in rel.get("files", []):
        if f.get("filename") == sys.argv[2]:
            print(f.get("sha256", ""))
            raise SystemExit(0)
raise SystemExit(1)
PY
}

manifest_latest_in_minor() { # $1 = 1.25 -> prints "1.25.14"
  python3 - "$MANIFEST" "$GOOS" "$GOARCH" "$1" <<'PY' 2>/dev/null || true
import json, re, sys
data = json.load(open(sys.argv[1]))
gos, arch, minor = sys.argv[2], sys.argv[3], sys.argv[4]
pat = re.compile(r"^go" + re.escape(minor) + r"\.(\d+)$")
best = None
for rel in data:
    for f in rel.get("files", []):
        if f.get("os") != gos or f.get("arch") != arch or f.get("kind") != "archive":
            continue
        m = pat.match(f.get("version", ""))
        if not m:
            continue
        patch = int(m.group(1))
        if best is None or patch > best[0]:
            best = (patch, f["version"])
if best:
    print(best[1][2:])  # strip leading "go"
PY
}

# ----------------------------------------------------------------- resolution --
fetch_manifest

if [ -z "$GO_VERSION" ]; then
  if [ -n "$REQUIRED_MINOR" ]; then
    minor="$REQUIRED_MINOR"
  else
    # Repo needs go 1.25.0 -> use the 1.25.x line (matches the project's
    # golang:1.25-bookworm docker fallback).
    minor="$(printf '%s\n' "$REPO_GO_VERSION" | cut -d. -f1,2)"
  fi
  GO_VERSION="$(manifest_latest_in_minor "$minor")"
  [ -n "$GO_VERSION" ] || die "could not resolve the latest Go $minor.x release for $GOOS/$GOARCH"
  log "repo requires go >= $REPO_GO_VERSION -> installing latest $GO_VERSION"
else
  log "using pinned version $GO_VERSION (repo requires go >= $REPO_GO_VERSION)"
fi

case "$GO_VERSION" in
  1.*) : ;;
  *) die "unexpected version format: $GO_VERSION" ;;
esac

TARBALL="go${GO_VERSION}.${GOOS}-${GOARCH}.tar.gz"
URL="${DOWNLOAD_BASE}/${TARBALL}"
EXPECTED_SHA="$(manifest_sha256 "$TARBALL")"
[ -n "$EXPECTED_SHA" ] || die "no official checksum published for $TARBALL"

# ------------------------------------------------------------- install target --
if [ "$INSTALL_MODE" = "system" ]; then
  INSTALL_ROOT="$SYSTEM_GO_ROOT"
  SUDO=""
  if [ "$(id -u)" -ne 0 ]; then
    command -v sudo >/dev/null 2>&1 || die "--system needs root or sudo"
    SUDO="sudo"
  fi
else
  INSTALL_ROOT="$USER_GO_ROOT"
  SUDO=""
fi

# --------------------------------------------------------------- stale cleanup --
# The old installation used GOROOT=$HOME/go. Any rc file exporting that GOROOT
# (or putting its bin first on PATH) would override the new toolchain, so the
# matching lines are removed before we install.
RC_FILES=()
for rc in "$HOME/.bashrc" "$HOME/.profile" "$HOME/.bash_profile"; do
  if [ -f "$rc" ]; then RC_FILES+=("$rc"); fi
done

stale_roots() {
  python3 - "${RC_FILES[@]:-}" <<'PY'
import os, re, sys
home = os.path.expanduser("~")
pat = re.compile(r'^\s*export\s+GOROOT\s*=\s*(.+?)\s*$')
roots = set()
for path in sys.argv[1:]:
    if not path:
        continue
    try:
        with open(path, encoding="utf-8", errors="surrogateescape") as fh:
            for line in fh:
                m = pat.match(line)
                if not m:
                    continue
                value = m.group(1).strip().strip('"').strip("'")
                value = value.replace("${HOME}", home).replace("$HOME", home)
                if value:
                    roots.add(value)
    except OSError:
        continue
for root in sorted(roots):
    print(root)
PY
}

STALE_ROOTS=()
while IFS= read -r root; do
  [ -n "$root" ] || continue
  [ "$root" = "$INSTALL_ROOT" ] && continue
  STALE_ROOTS+=("$root")
done < <(stale_roots)

# ------------------------------------------------------------------- download --
TARBALL_PATH="$TMPDIR_SCRIPT/$TARBALL"

download() {
  log "downloading $URL"
  curl -fL --retry 3 --retry-delay 2 --connect-timeout 20 -o "$TARBALL_PATH" "$URL" \
    || die "download failed: $URL"
  log "verifying sha256…"
  local actual
  actual="$(sha256sum "$TARBALL_PATH" | cut -d' ' -f1)"
  [ "$actual" = "$EXPECTED_SHA" ] || die "checksum mismatch for $TARBALL
  expected $EXPECTED_SHA
  actual   $actual"
  log "checksum OK"
}

# True when the exact requested version is already installed and usable.
already_installed() {
  local bin="$INSTALL_ROOT/bin/go"
  [ -x "$bin" ] || return 1
  head -c 4 "$bin" | LC_ALL=C grep -q 'ELF' || return 1
  [ "$(env -u GOROOT "$bin" version 2>/dev/null | awk '{print $3}')" = "go$GO_VERSION" ] || return 1
  return 0
}

install_tree() {
  log "installing into $INSTALL_ROOT…"
  local staging="$TMPDIR_SCRIPT/stage"
  mkdir -p "$staging"
  tar -C "$staging" -xzf "$TARBALL_PATH" || die "failed to unpack $TARBALL"
  [ -x "$staging/go/bin/go" ] || die "unpacked archive does not contain go/bin/go"
  head -c 4 "$staging/go/bin/go" | LC_ALL=C grep -q 'ELF' || die "unpacked go binary is not a native executable"

  if [ -e "$INSTALL_ROOT" ]; then
    local backup="$TMPDIR_SCRIPT/previous"
    rm -rf "$backup"
    mv "$INSTALL_ROOT" "$backup"
    mv "$staging/go" "$INSTALL_ROOT" || { mv "$backup" "$INSTALL_ROOT"; die "install failed, previous install restored"; }
    rm -rf "$backup"
  else
    mv "$staging/go" "$INSTALL_ROOT"
  fi
}

# --------------------------------------------------------------- shell wiring --
MANAGED_BEGIN="# >>> go toolchain (managed by installgo.sh) >>>"
MANAGED_END="# <<< go toolchain (managed by installgo.sh) <<<"

# Drop `export GOROOT=<old root>` and any PATH line that puts <old root>/bin
# first: the old installation would otherwise shadow the new toolchain.
remove_stale_rc_lines() {
  [ "${#STALE_ROOTS[@]}" -gt 0 ] || return 0
  [ "${#RC_FILES[@]}" -gt 0 ] || return 0

  log "removing stale GOROOT/PATH entries for: ${STALE_ROOTS[*]}"
  python3 - "${RC_FILES[@]}" -- "${STALE_ROOTS[@]}" <<'PY'
import re, shutil, sys
args = sys.argv[1:]
sep = args.index("--")
files, roots = args[:sep], args[sep+1:]
goroot_re = re.compile(r'^\s*export\s+GOROOT\s*=')
for path in files:
    try:
        lines = open(path, encoding="utf-8", errors="surrogateescape").read().splitlines(keepends=True)
    except OSError:
        continue
    kept, changed = [], False
    for line in lines:
        stripped = line.strip()
        if goroot_re.match(stripped):
            value = stripped.split("=", 1)[1].strip().strip('"').strip("'")
            if value in roots:
                changed = True
                continue
        if stripped.startswith("export PATH=") and any(f"{r}/bin" in stripped for r in roots):
            changed = True
            continue
        kept.append(line)
    if changed:
        shutil.copy2(path, path + ".bak")
        open(path, "w", encoding="utf-8", errors="surrogateescape").write("".join(kept))
        print(f"updated {path} (backup: {path}.bak)")
PY
}

# (Re)write the managed block in an rc file: exports GOROOT and puts the Go
# bin directory first on PATH. The block is replaced in place on re-runs.
write_managed_block() { # $1 = rc file, $2 = GOROOT value, $3 = PATH value
  local rc="$1" goroot_value="$2" path_value="$3"
  log "writing managed Go block into $rc"
  python3 - "$rc" "$MANAGED_BEGIN" "$MANAGED_END" "$goroot_value" "$path_value" <<'PY'
import os, shutil, sys
path, begin, end, goroot, pathval = sys.argv[1:6]
block = (f"{begin}\n"
         f"export GOROOT=\"{goroot}\"\n"
         f"export PATH=\"{pathval}:$PATH\"\n"
         f"{end}\n")
try:
    content = open(path, encoding="utf-8", errors="surrogateescape").read()
except FileNotFoundError:
    content = ""
out, skipping = [], False
for line in content.splitlines(keepends=True):
    if line.strip() == begin:
        skipping = True
        continue
    if line.strip() == end:
        skipping = False
        continue
    if not skipping:
        out.append(line)
body = "".join(out).rstrip("\n") + "\n\n" + block
if os.path.exists(path):
    shutil.copy2(path, path + ".bak")
open(path, "w", encoding="utf-8", errors="surrogateescape").write(body)
print(f"updated {path} (backup: {path}.bak)")
PY
}

# A wrapper is used instead of a plain symlink so an inherited GOROOT from an
# older installation can never be paired with the new standard library
# ("compile: version go1.22.2 does not match go tool version go1.25.14").
write_wrapper() { # $1 = wrapper path, $2 = real binary path
  local wrapper="$1" real="$2"
  [ "$wrapper" != "$real" ] || die "refusing to write the wrapper over the real binary ($real)"
  mkdir -p "$(dirname "$wrapper")"
  rm -rf "$wrapper"   # never write through a symlink into the install tree
  cat >"$wrapper" <<EOF
#!/bin/sh
# Managed by installgo.sh - forwards to the Go toolchain in $INSTALL_ROOT.
# Overrides an inherited GOROOT that points at a different installation.
GOROOT="$INSTALL_ROOT"
export GOROOT
exec "$real" "\$@"
EOF
  chmod 0755 "$wrapper"
}

link_user_bin() {
  write_wrapper "$HOME/.local/bin/go" "$INSTALL_ROOT/bin/go"
  write_wrapper "$HOME/.local/bin/gofmt" "$INSTALL_ROOT/bin/gofmt"
}

install_system_profile() {
  local profile="/etc/profile.d/go.sh"
  local content="#!/bin/sh
export GOROOT=$INSTALL_ROOT
export PATH=\$GOROOT/bin:\$PATH
"
  if [ "$(id -u)" -eq 0 ]; then
    printf '%s' "$content" >"$profile"
    chmod 0644 "$profile"
    write_wrapper /usr/local/bin/go "$INSTALL_ROOT/bin/go"
    write_wrapper /usr/local/bin/gofmt "$INSTALL_ROOT/bin/gofmt"
  else
    printf '%s' "$content" | sudo tee "$profile" >/dev/null
    local tmpwrap
    tmpwrap="$TMPDIR_SCRIPT/wrapper"
    write_wrapper "$tmpwrap" "$INSTALL_ROOT/bin/go"
    sudo install -m 0755 "$tmpwrap" /usr/local/bin/go
    write_wrapper "$tmpwrap" "$INSTALL_ROOT/bin/gofmt"
    sudo install -m 0755 "$tmpwrap" /usr/local/bin/gofmt
  fi
}

# ------------------------------------------------------------------ verify --
verify() {
  local go_bin="$INSTALL_ROOT/bin/go"
  [ -x "$go_bin" ] || die "$go_bin missing after install"

  local version
  version="$("$go_bin" version)"
  log "installed: $version"

  local goroot
  goroot="$(GOROOT= "$go_bin" env GOROOT)"
  [ "$goroot" = "$INSTALL_ROOT" ] || die "unexpected GOROOT: $goroot (want $INSTALL_ROOT)"

  # The whole point: the repo modules must build with the local toolchain
  # instead of triggering a toolchain download.
  local mod moddir ok=1
  while IFS= read -r mod; do
    moddir="$(dirname "$mod")"
    if ! (cd "$moddir" && GOTOOLCHAIN=local "$go_bin" list -m >/dev/null 2>&1); then
      warn "module $mod cannot be satisfied by the local toolchain:"
      (cd "$moddir" && GOTOOLCHAIN=local "$go_bin" list -m 2>&1 | sed 's/^/    /') || true
      ok=0
    fi
  done < <(find "$REPO_ROOT" \( -name node_modules -o -name '.*' \) -prune -o -name go.mod -print 2>/dev/null || true)
  if [ "$ok" -eq 1 ]; then
    log "all repo modules are satisfied by the local toolchain (no download needed)"
  else
    die "the installed toolchain does not satisfy every repo module"
  fi

  smoke_test
}

# Compile and run a tiny program with a clean environment: proves the whole
# toolchain (compiler + standard library) works from the install directory.
smoke_test() {
  local dir="$TMPDIR_SCRIPT/smoke"
  mkdir -p "$dir"
  cat >"$dir/main.go" <<'GO'
package main

import "fmt"

func main() { fmt.Println("go toolchain OK") }
GO
  cat >"$dir/go.mod" <<'MOD'
module installgo.smoke

go 1.21
MOD
  (cd "$dir" && env -u GOROOT GOFLAGS=-mod=mod "$INSTALL_ROOT/bin/go" build -o "$dir/hello" .) \
    || die "compilation smoke test failed"
  "$dir/hello" >/dev/null || die "compiled binary failed to run"
  log "compile + run smoke test OK"
}

# The wrapper must survive an inherited GOROOT from an older installation.
wrapper_test() { # $1 = wrapper path
  local wrapper="$1"
  [ -x "$wrapper" ] || return 0
  local resolved
  resolved="$(GOROOT=/nonexistent/stale/root "$wrapper" env GOROOT 2>/dev/null || true)"
  [ "$resolved" = "$INSTALL_ROOT" ] \
    || die "wrapper $wrapper does not override a stale GOROOT (got: $resolved)"
  log "wrapper ignores a stale inherited GOROOT"
}

# --------------------------------------------------------------------- run --
if [ "$DRY_RUN" -eq 1 ]; then
  log "dry run - no changes will be made"
  log "  version : go$GO_VERSION ($GOOS/$GOARCH)"
  log "  target  : $INSTALL_ROOT"
  log "  sha256  : $EXPECTED_SHA"
  log "  source  : $URL"
  log "  rc files: ${RC_FILES[*]:-none}"
  if [ "${#STALE_ROOTS[@]}" -gt 0 ]; then
    log "  stale GOROOT entries to remove: ${STALE_ROOTS[*]}"
  fi
  exit 0
fi

if [ "$ASSUME_YES" -eq 0 ] && [ -t 0 ]; then
  printf 'Install Go %s into %s? [y/N] ' "$GO_VERSION" "$INSTALL_ROOT"
  read -r reply
  case "$reply" in
    y|Y|yes|YES) : ;;
    *) die "aborted by user" ;;
  esac
fi

if already_installed; then
  log "go$GO_VERSION is already installed in $INSTALL_ROOT - skipping download"
else
  download
  install_tree
fi

if [ "$INSTALL_MODE" = "system" ]; then
  remove_stale_rc_lines
  install_system_profile
  write_managed_block "$HOME/.bashrc" "/usr/local/go" "/usr/local/go/bin"
  SHIM_DIR="/usr/local/bin"
  wrapper_test /usr/local/bin/go
else
  remove_stale_rc_lines
  link_user_bin
  write_managed_block "$HOME/.bashrc" '$HOME/.local/go' '$HOME/.local/go/bin'
  SHIM_DIR="$HOME/.local/bin"
  wrapper_test "$HOME/.local/bin/go"
fi

verify

if [ -n "${GOROOT:-}" ] && [ "$GOROOT" != "$INSTALL_ROOT" ]; then
  warn "this shell still exports GOROOT=$GOROOT (left over from the old install)"
  warn "run 'unset GOROOT' or open a new terminal to drop it"
fi

# --------------------------------------------------------------- check build --
if [ "$CHECK_BUILD" -eq 1 ]; then
  if ! command -v node >/dev/null 2>&1; then
    warn "node not found - skipping the rebuild check"
  else
    log "rebuilding agent2 with the new toolchain…"
    (cd "$REPO_ROOT" && PATH="$SHIM_DIR:$PATH" node scripts/build-agent2.mjs --force) \
      || die "agent2 build failed"
    log "rebuilding orchestrator with the new toolchain…"
    (cd "$REPO_ROOT" && PATH="$SHIM_DIR:$PATH" node scripts/build-orchestrator.mjs --force) \
      || die "orchestrator build failed"
    log "rebuild OK - no docker fallback, no toolchain download"
  fi
fi

cat <<EOF

$(log "done.")

Next steps:
  * open a new shell, or run:  source ~/.bashrc
  * if your current shell still has the old GOROOT:  unset GOROOT
  * verify:                  go version && go env GOROOT
  * rebuild the binaries:    cd $REPO_ROOT && npm run dev
EOF
