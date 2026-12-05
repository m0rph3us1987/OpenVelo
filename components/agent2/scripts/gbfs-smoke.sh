#!/usr/bin/env bash
# Manual smoke test of the gbfs repository mode against the real gbfs binary
# and FUSE (not part of `go test ./...`). It runs the gbfssmoke-tagged Go test
# (internal/job/gbfs_smoke_test.go) inside the agent image, with the same FUSE
# provisioning the orchestrator gives agent containers: a local bare origin, a
# shared clone (the /shared_repo stand-in), `gbfs mount` of the staging branch,
# the remote-wins reset, a job commit, push and (fake) pull request.
#
#   (cd ../.. && npm run docker-image-agent2-linux)   # builds openvelo-agent2:linux
#   scripts/gbfs-smoke.sh [image]
#
# Without the image, any image with Go 1.24, git and fuse3 works if the gbfs
# binary is mounted, e.g.:
#   GBFS=../gbfs/gbfs scripts/gbfs-smoke.sh golang:1.24-bookworm
set -euo pipefail
cd "$(dirname "$0")/.."
image="${1:-openvelo-agent2:linux}"
extra=()
setup=""
if [[ -n "${GBFS:-}" ]]; then
  extra+=(-v "$(realpath "$GBFS"):/gbfs/gbfs:ro")
  setup="(command -v fusermount3 >/dev/null || (apt-get update -qq && apt-get install -y -qq fuse3 >/dev/null)) && "
fi
exec docker run --rm \
  --device /dev/fuse --cap-add SYS_ADMIN --security-opt apparmor:unconfined \
  -v "$PWD:/src" -w /src \
  -v agent-gomod:/go/pkg/mod -v agent-gocache:/root/.cache/go-build \
  "${extra[@]}" \
  -e GIT_AUTHOR_NAME=smoke -e GIT_AUTHOR_EMAIL=smoke@test -e GIT_COMMITTER_NAME=smoke -e GIT_COMMITTER_EMAIL=smoke@test \
  --entrypoint bash "$image" -c "${setup}export PATH=/usr/local/go/bin:\$PATH && /gbfs/gbfs || true; go test -count=1 -tags gbfssmoke -run TestGbfsSmoke -v ./internal/job"
