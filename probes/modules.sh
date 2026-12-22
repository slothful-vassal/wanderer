#!/bin/bash
set -euo pipefail
umask 077
toolchain=${1:?built photo-toolchain image}
db=$(realpath "${2:?db directory}")
mod=$(realpath "${3:?verified/downloaded Go module cache}")
cache=$(realpath "${4:?Go build cache}")
meili=${5:-}
fixtures=${6:-$(dirname "$db")}
mode=${PROBE_MODULE:-all}
case "$mode" in all|backend|worker) ;; *) exit 2 ;; esac

args=(--pull=never --rm --init --network none --cpus 4 --memory 8g
  --user "$(id -u):$(id -g)" --tmpfs /tmp:rw,exec,nosuid,nodev,size=3g
  --mount "type=bind,src=$db,dst=/app,readonly"
  --mount "type=bind,src=$mod,dst=/gomod,readonly"
  --mount "type=bind,src=$cache,dst=/gocache"
  --env HOME=/tmp --env GOPATH=/tmp/go --env GOCACHE=/gocache --env GOMODCACHE=/gomod
  --env GOPROXY=off --env "GOFLAGS=-mod=readonly -p=4" --env GOENV=off --env GOWORK=off --env GOTOOLCHAIN=local)
if [[ -n $meili ]]; then
  args+=(--mount "type=bind,src=$meili,dst=/test-meili,readonly" --env WANDERER_TEST_MEILISEARCH=/test-meili/launch
    --env MEILI_MAX_INDEXING_THREADS=2)
fi

backend_rc=skipped
if [[ $mode != worker ]]; then
  backend_rc=0
  docker run "${args[@]}" --env CGO_ENABLED=0 \
    --mount "type=bind,src=$fixtures/fixtures/gpx-corpus,dst=/fixtures/gpx-corpus,readonly" \
    --mount "type=bind,src=$fixtures/plugins/strava/plugin.json,dst=/plugins/strava/plugin.json,readonly" \
    --mount "type=bind,src=$fixtures/plugins/komoot/plugin.json,dst=/plugins/komoot/plugin.json,readonly" \
    --mount "type=bind,src=$fixtures/web/src/lib/util/icon_util.ts,dst=/web/src/lib/util/icon_util.ts,readonly" \
    --workdir /app "$toolchain" bash -euc '
  set -o pipefail
  go version
  go mod verify
  go list -deps . | sort > /tmp/deps
  if grep -E "govips|runtime/cgo" /tmp/deps; then exit 1; fi
  if [[ -n ${WANDERER_TEST_MEILISEARCH:-} ]]; then "$WANDERER_TEST_MEILISEARCH" --version; fi
  go test -count=1 -v ./commands -run TestPhotoDemo
  echo "backend: go vet ./..."
  go vet ./...
  echo "backend: go test -count=1 -timeout 30m ./..."
  go test -count=1 -timeout 30m ./...
  ' || backend_rc=$?
fi

worker_rc=skipped
if [[ $mode != backend ]]; then
  worker_rc=0
  docker run "${args[@]}" --env CGO_ENABLED=1 --workdir /app/photo-worker "$toolchain" bash -euc '
  go version
  pkg-config --modversion vips
  go mod verify
  go test -count=1 -v ./...
  echo "photo-worker: go vet ./..."
  go vet ./...
  echo "photo-worker: go test -count=1 -timeout 30m ./..."
  go test -count=1 -timeout 30m ./...
  ' || worker_rc=$?
fi
printf 'backend status: %s; photo-worker status: %s\n' "$backend_rc" "$worker_rc"
[[ $backend_rc == skipped || $backend_rc == 0 ]] && [[ $worker_rc == skipped || $worker_rc == 0 ]]
