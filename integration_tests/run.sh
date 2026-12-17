#!/usr/bin/env bash
# Runs the dashboard contract tests end to end:
#   1. starts a fresh, unsecured Elasticsearch
#   2. starts the EDOT collector with edot-collector-config.yml
#   3. sends traces and logs with telemetrygen
#   4. waits until the data has landed
#   5. runs the Go tests
# Both containers are removed afterwards, so every run starts from empty data.
#
# Usage (from anywhere; this file lives in <repo>/integration_tests/):
#   ./integration_tests/run.sh
#   PACKAGE=system_otel STACK_VERSION=9.6.0 ./integration_tests/run.sh
#   KEEP=1 ./integration_tests/run.sh      # leave the containers running to debug
#
# Other settings:
#   FEATURE_GATES     comma-separated collector feature gates, e.g.
#                     FEATURE_GATES=scraper.process.EmitV1SystemConventions
#   INTEGRATIONS_DIR  directory that contains packages/ (default: the repo root)
#   SETTLE_SECONDS    extra wait after data lands, so counters have several
#                     samples for RATE() (default: 0)

set -euo pipefail

PACKAGE="${PACKAGE:-system_otel}"
STACK_VERSION="${STACK_VERSION:-9.6.0}"
RUNTIME="${CONTAINER_RUNTIME:-podman}"
ES_URL="${ES_URL:-http://localhost:9200}"
OTLP_ENDPOINT="${OTLP_ENDPOINT:-localhost:4317}"
KEEP="${KEEP:-0}"
FEATURE_GATES="${FEATURE_GATES:-}"
SETTLE_SECONDS="${SETTLE_SECONDS:-0}"
TELEMETRYGEN="${TELEMETRYGEN:-0}"
# Index patterns that must contain documents before the tests start.
# These are what system_otel needs; extend the list for other packages.
WAIT_FOR="${WAIT_FOR:-metrics-hostmetricsreceiver.otel-* metrics-transaction.1m.otel-* traces-*.otel-* logs-*.otel-*}"

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(dirname "$HERE")"
CONFIG="$HERE/edot-collector-config.yml"
# Where the test looks for packages/<name>/kibana/dashboard. Made absolute
# because go test runs from inside integration_tests/.
PACKAGES_ROOT="${INTEGRATIONS_DIR:-$ROOT}"
[ -d "$PACKAGES_ROOT/packages" ] || { echo "ERROR: no packages/ directory under $PACKAGES_ROOT" >&2; exit 1; }
PACKAGES_ROOT="$(cd "$PACKAGES_ROOT" && pwd)"
ES_NAME="contract-es"
COLLECTOR_NAME="contract-edot"

log() { printf '\n==> %s\n' "$*"; }
die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

cleanup() {
  status=$?
  if [ "$status" -ne 0 ]; then
    log "Run failed. Last collector log lines:"
    "$RUNTIME" logs --tail 30 "$COLLECTOR_NAME" 2>&1 || true
  fi
  if [ "$KEEP" = "1" ]; then
    log "KEEP=1: leaving $ES_NAME and $COLLECTOR_NAME running"
  else
    "$RUNTIME" rm -f "$COLLECTOR_NAME" "$ES_NAME" >/dev/null 2>&1 || true
  fi
  exit "$status"
}

# doc_count <index-pattern>: number of documents, 0 if none or unreachable.
doc_count() {
  curl -s "$ES_URL/$1/_count" | grep -o '"count":[0-9]*' | cut -d: -f2 || true
}

# ---------- 0. Preconditions ----------

command -v "$RUNTIME" >/dev/null || die "$RUNTIME not found"
command -v go >/dev/null || die "go not found"
command -v curl >/dev/null || die "curl not found"
[ -f "$CONFIG" ] || die "collector config not found: $CONFIG"

# Remove leftovers from a previous run, then make sure nothing else owns the port.
"$RUNTIME" rm -f "$COLLECTOR_NAME" "$ES_NAME" >/dev/null 2>&1 || true
if curl -s -o /dev/null "$ES_URL"; then
  die "something is already answering on $ES_URL; stop it first so the run starts from empty data"
fi

trap cleanup EXIT

# ---------- 1. Elasticsearch ----------

log "Starting Elasticsearch $STACK_VERSION"
"$RUNTIME" run -d --name "$ES_NAME" \
  -p 9200:9200 \
  -e discovery.type=single-node \
  -e xpack.security.enabled=false \
  -m 2g \
  "docker.elastic.co/elasticsearch/elasticsearch:$STACK_VERSION" >/dev/null

for i in $(seq 1 60); do
  if curl -sf -o /dev/null "$ES_URL/_cluster/health?wait_for_status=yellow&timeout=1s"; then
    break
  fi
  [ "$i" -eq 60 ] && die "Elasticsearch did not come up within 120s ($RUNTIME logs $ES_NAME)"
  sleep 2
done
echo "Elasticsearch is up"

# ---------- 2. EDOT collector ----------

collector_args=(--config /etc/otelcol-config.yml)
if [ -n "$FEATURE_GATES" ]; then
  collector_args+=("--feature-gates=$FEATURE_GATES")
fi

log "Starting EDOT collector $STACK_VERSION${FEATURE_GATES:+ with feature gates: $FEATURE_GATES}"
# If the mounts are denied on an SELinux host, add: --security-opt label=disable
"$RUNTIME" run -d --name "$COLLECTOR_NAME" \
  --network host \
  --user 0:0 \
  -e ELASTIC_AGENT_OTEL=true \
  -v /:/hostfs:ro \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v "$CONFIG:/etc/otelcol-config.yml:ro" \
  "docker.io/elastic/elastic-agent:$STACK_VERSION" \
  "${collector_args[@]}" >/dev/null

otlp_host="${OTLP_ENDPOINT%:*}"
otlp_port="${OTLP_ENDPOINT##*:}"
for i in $(seq 1 30); do
  if (exec 3<>"/dev/tcp/$otlp_host/$otlp_port") 2>/dev/null; then
    break
  fi
  if [ "$i" -eq 30 ]; then
    die "collector is not listening on $OTLP_ENDPOINT after 60s"
  fi
  sleep 2
done
echo "Collector is accepting OTLP on $OTLP_ENDPOINT"

# ---------- 3. telemetrygen ----------

if [ "${TELEMETRYGEN:-1}" = "1" ]; then
  if ! command -v telemetrygen >/dev/null; then
    log "Installing telemetrygen"
    go install github.com/open-telemetry/opentelemetry-collector-contrib/cmd/telemetrygen@latest
    PATH="$PATH:$(go env GOPATH)/bin"
  fi

  log "Sending traces and logs"
  telemetrygen traces --otlp-insecure --otlp-endpoint "$OTLP_ENDPOINT" --duration 20s >/dev/null 2>&1
  telemetrygen logs   --otlp-insecure --otlp-endpoint "$OTLP_ENDPOINT" --duration 5s  >/dev/null 2>&1
fi

# ---------- 4. Wait for the data ----------

log "Waiting for data to land (the APM metrics take a minute or two)"
for pattern in $WAIT_FOR; do
  for i in $(seq 1 90); do
    n="$(doc_count "$pattern")"
    if [ "${n:-0}" -gt 0 ]; then
      echo "  $pattern: $n documents"
      break
    fi
    [ "$i" -eq 90 ] && die "no documents in $pattern after 180s"
    sleep 2
  done
done

if [ "$SETTLE_SECONDS" -gt 0 ]; then
  echo "  waiting ${SETTLE_SECONDS}s more for additional samples"
  sleep "$SETTLE_SECONDS"
fi

# ---------- 5. Tests ----------

log "Running tests for $PACKAGE"
cd "$ROOT"
# -count=1 disables Go's test cache, which cannot see that Elasticsearch changed.
INTEGRATIONS_DIR="$PACKAGES_ROOT" PACKAGE="$PACKAGE" ES_URL="$ES_URL" \
  go test -count=1 -v ./integration_tests/
