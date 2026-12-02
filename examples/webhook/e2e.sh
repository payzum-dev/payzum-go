#!/usr/bin/env bash
# End-to-end check of the webhook receiver against genuinely signed deliveries.
#
# The conformance server signs with the shared test secret and POSTs over real
# HTTP, so the handler's real HTTP path is exercised — not a unit-test shortcut.
set -euo pipefail
cd "$(dirname "$0")"
ROOT="$(cd ../../.. && pwd)"
CONF="$ROOT/payzum-conformance"
CA="$CONF/certs/ca.crt"
SECRET="payzum_test_webhook_secret_do_not_use_in_production"
URL="https://localhost:8443"
PORT="${WEBHOOK_PORT:-18099}"
APP="http://localhost:$PORT"
ADDR="127.0.0.1:$PORT"

WORKDIR="$(mktemp -d)"
SERVER_PID=""
APP_PID=""
cleanup() {
  [ -n "$APP_PID" ] && kill "$APP_PID" 2>/dev/null || true
  [ -n "$SERVER_PID" ] && kill "$SERVER_PID" 2>/dev/null || true
  rm -rf "$WORKDIR"
}
trap cleanup EXIT

( cd "$CONF" && ./certs/gen.sh )

if ! curl -sS --cacert "$CA" "$URL/v1/status" >/dev/null 2>&1; then
  ( cd "$CONF" && node server/server.mjs >"$WORKDIR/conformance.log" 2>&1 ) &
  SERVER_PID=$!
  for _ in $(seq 1 50); do
    curl -sS --cacert "$CA" "$URL/v1/status" >/dev/null 2>&1 && break
    sleep 0.2
  done
fi

go build -o "$WORKDIR/payzum-webhook-example" .
PAYZUM_WEBHOOK_SECRET="$SECRET" ADDR="$ADDR" "$WORKDIR/payzum-webhook-example" >"$WORKDIR/app.log" 2>&1 &
APP_PID=$!

for _ in $(seq 1 50); do
  curl -sS -m 1 "$APP/last" >/dev/null 2>&1 && break
  sleep 0.2
done

pass=0; fail=0
check() {
  if [ "$2" = "1" ]; then pass=$((pass+1)); echo "  ok   $1"; else fail=$((fail+1)); echo "  FAIL $1"; fi
}

deliver() {
  curl -sS -m 10 --cacert "$CA" -X POST "$URL/__deliver-ipn" \
    -H 'Content-Type: application/json' \
    -d "{\"url\":\"$APP/webhooks/payzum\",\"scheme\":\"$1\",\"eventAt\":$2}"
}

echo "== firma válida liquida"
out=$(deliver payment_ipn "$(date +%s)")
check "acepta una entrega firmada" "$(echo "$out" | grep -c '"status":200')"
last=$(curl -sS -m 5 "$APP/last")
check "marca finished" "$(echo "$last" | grep -c '"status":"finished"')"

echo "== reentrega con el mismo event id"
deliver payment_ipn "$(date +%s)" >/dev/null
last=$(curl -sS -m 5 "$APP/last")
check "la reentrega es no-op" "$(echo "$last" | grep -c '"reason":"duplicate"')"

echo "== event_at fuera de ventana"
out=$(deliver payment_ipn "$(( $(date +%s) - 700 ))")
check "rechaza un evento viejo con 401" "$(echo "$out" | grep -c '"status":401')"
last=$(curl -sS -m 5 "$APP/last")
check "el motivo es stale_event" "$(echo "$last" | grep -c 'stale_event')"

echo "== cabecera de la familia equivocada"
out=$(deliver mass_payout "$(date +%s)")
check "rechaza la cabecera de mass-payout" "$(echo "$out" | grep -c '"status":401')"
last=$(curl -sS -m 5 "$APP/last")
check "el motivo es missing_header" "$(echo "$last" | grep -c 'missing_header')"

echo
echo "$pass passed, $fail failed"
[ "$fail" -eq 0 ]
