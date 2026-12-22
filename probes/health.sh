#!/bin/bash
set -euo pipefail
umask 077
image=${1:?Wanderer image}
work=${2:?new proof directory}
meili=${3:-getmeili/meilisearch:v1.36.0}
mode=${4:-default}
serve_flags=()
expected_args='["serve","--http=0.0.0.0:8090","--dir=/pb_data"]'
case "$mode" in
  default) ;;
  origins)
    serve_flags=(--origins=https://example.invalid)
    expected_args='["serve","--http=0.0.0.0:8090","--dir=/pb_data","--origins=https://example.invalid"]'
    ;;
  *) echo 'Usage: health.sh IMAGE NEW_PROOF_DIR [MEILI_IMAGE [default|origins]]' >&2; exit 2 ;;
esac
net= pb= search=
redact_installer() {
  # Even the throwaway fresh DB emits a PocketBase bootstrap link.
  sed -E 's@(pbinstall)[^[:space:]]*@\1/[redacted]@g'
}
failed() {
  printf 'health (%s): %s (exit %d)\n' "$mode" "$1" "$2" >&2
}
cleanup() {
  rc=$?
  trap - EXIT
  if ((rc != 0)); then failed "$check" "${diagnostic_rc:-$rc}"; fi
  if [[ -n $pb ]]; then
    docker logs --tail 300 "$pb" 2>&1 | redact_installer > "$work/pocketbase.log" \
      || { failed 'collect PocketBase logs' "$?"; rc=1; }
    docker rm -f -v "$pb" >/dev/null 2>&1 || { failed 'remove PocketBase' "$?"; rc=1; }
  fi
  if [[ -n $search ]]; then
    docker logs --tail 100 "$search" > "$work/meilisearch.log" 2>&1 \
      || { failed 'collect Meilisearch logs' "$?"; rc=1; }
    docker rm -f -v "$search" >/dev/null 2>&1 || { failed 'remove Meilisearch' "$?"; rc=1; }
  fi
  if [[ -n $net ]]; then
    docker network rm "$net" >/dev/null 2>&1 || { failed 'remove test network' "$?"; rc=1; }
  fi
  exit "$rc"
}
check='inspect image CMD'
diagnostic_rc=
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

cmd=$(docker image inspect --format '{{json .Config.Cmd}}' "$image" 2>/dev/null) \
  || { diagnostic_rc=$?; exit 1; }
check='image CMD must be null'
test "$cmd" = null
check='create proof directory'
mkdir "$work" 2>/dev/null
check='create internal test network'
net=$(docker network create --internal "wanderer-photo-split-r2-$(basename "$work")-$$" 2>/dev/null)
check='verify internal test network'
test "$(docker network inspect --format '{{.Internal}}' "$net" 2>/dev/null)" = true
check='start Meilisearch'
search=$(docker run --pull=never -d --network "$net" --network-alias search \
  --tmpfs /meili_data:rw,nosuid,nodev --cpus 2 --memory 2g --log-driver local \
  --env MEILI_NO_ANALYTICS=true --env MEILI_MAX_INDEXING_THREADS=2 --entrypoint /bin/meilisearch "$meili" \
  --master-key photo-smoke-only-dummy-meili-key-012345 --no-analytics --http-addr 0.0.0.0:7700 2>/dev/null)

check='start PocketBase'
pb=$(docker run --pull=never -d --network "$net" \
  --tmpfs /pb_data:rw,nosuid,nodev --cpus 2 --memory 2g --log-driver local \
  --env MEILI_URL=http://search:7700 --env MEILI_MASTER_KEY=photo-smoke-only-dummy-meili-key-012345 \
  --env POCKETBASE_ENCRYPTION_KEY=0123456789abcdef0123456789abcdef \
  --env ORIGIN=http://wanderer.invalid "$image" "${serve_flags[@]}" 2>/dev/null)

check='verify PocketBase serve arguments'
actual=$(docker container inspect --format '{{.Path}} {{json .Args}}' "$pb" 2>/dev/null)
printf 'Expected: /pocketbase %s\nActual:   %s\n' "$expected_args" "$actual" > "$work/argv.txt"
test "$actual" = "/pocketbase $expected_args"
check='inspect test container isolation'
docker container inspect --format \
  'Published ports: {{json .HostConfig.PortBindings}} Network: {{.HostConfig.NetworkMode}}' "$pb" "$search" \
  > "$work/isolation.txt" 2>/dev/null
check='PocketBase health probe'
for ((attempt=1; attempt<=45; attempt++)); do
  if docker exec "$pb" /curl --silent --show-error --fail --max-time 2 --include \
      http://127.0.0.1:8090/health > "$work/health.http" 2> "$work/health.last-error"; then
    break
  else
    probe_rc=$?
  fi
  if ((attempt == 45)); then
    check='PocketBase health probe exhausted 45 attempts; last probe'
    diagnostic_rc=$probe_rc
    exit 1
  fi
  sleep 1
done
check='PocketBase health response (expected HTTP 200 and status ok)'
grep -Fq '200 OK' "$work/health.http"
grep -Fq '{"status":"ok"}' "$work/health.http"
check='Meilisearch health probe'
docker exec "$pb" /curl --silent --show-error --fail --max-time 2 --include \
  http://search:7700/health > "$work/meili-health.http" 2> "$work/meili-health.stderr"
check='Meilisearch health response (expected status available)'
grep -Fq '{"status":"available"}' "$work/meili-health.http"
for ((attempt=1; attempt<=30; attempt++)); do
  check='read PocketBase startup logs'
  docker logs --tail 300 "$pb" 2>&1 | redact_installer > "$work/startup.log"
  check='wait for PocketBase track backfill to complete (30 attempts)'
  if grep -Fq 'backfill track completed' "$work/startup.log"; then break; fi
  test "$attempt" -lt 30
  sleep 1
done
check='verify PocketBase startup or backfill marker'
grep -Eq '^(.*Server started|.*backfill (polyline|track))' "$work/startup.log"
check='PocketBase startup reported an initialization error'
if grep -Eiq 'initData failed|Unable to (initialize search|repair rebuilt search)|failed to initialize instance actor' "$work/startup.log"; then
  exit 1
fi
