#!/usr/bin/env bash
# Kills a gateway while three of them share one customer's monthly quota, then compares the
# limit with what the backends received and what was billed. Needs the stack from `make up`,
# with no other traffic on it.
set -euo pipefail
cd "$(dirname "$0")/.."

LIMIT=300

setting() { # name, default
  local value
  value=$(grep "^$1=" .env | cut -d= -f2-) || true
  echo "${value:-$2}"
}

[ -f .env ] || { echo "Run 'make up' first." >&2; exit 1; }
if [ "$(setting QUOTA_MODE simple)" != simple ]; then
  # In batch mode a crash may take a customer over the limit, so there is no exact number to show.
  echo "The demo is for QUOTA_MODE=simple. Change it in .env and run 'make up' again." >&2
  exit 1
fi

token=$(setting ADMIN_TOKEN "")
admin=http://127.0.0.1:$(setting GATEWAY1_ADMIN_HOST_PORT 9091)
admin2=http://127.0.0.1:$(setting GATEWAY2_ADMIN_HOST_PORT 9092)
gateways=(
  "http://127.0.0.1:$(setting GATEWAY1_HOST_PORT 8090)"
  "http://127.0.0.1:$(setting GATEWAY2_HOST_PORT 8091)"
  "http://127.0.0.1:$(setting GATEWAY3_HOST_PORT 8092)"
)
backends=(
  "http://127.0.0.1:$(setting BACKEND1_HOST_PORT 8081)"
  "http://127.0.0.1:$(setting BACKEND2_HOST_PORT 8082)"
  "http://127.0.0.1:$(setting BACKEND3_HOST_PORT 8083)"
)

call() { curl -fsS --max-time 10 -H "Authorization: Bearer $token" "$@"; }
field() { grep -oE "\"$1\":\"?[^\",}]*" | head -1 | sed -E 's/.*:"?//'; }

# How many requests the backends have received, by their own records.
received() {
  curl -fsS --max-time 10 "${backends[@]/%//received}" |
    grep -oE '":[0-9]+' | tr -d '":' | awk '{ n += $1 } END { print n }'
}

answers=$(mktemp -d)
clients=()
killed=
cleanup() {
  [ ${#clients[@]} -eq 0 ] || kill "${clients[@]}" 2>/dev/null || true
  [ -z "$killed" ] || docker compose --progress quiet start gateway2
  rm -rf "$answers"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

docker compose exec -T postgres sh -c "psql -q -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\" -c \
  \"INSERT INTO plans (id, per_minute, per_month) VALUES ('demo', 100000, $LIMIT) ON CONFLICT DO NOTHING\""
customer=$(call -d '{"name":"demo","plan":"demo"}' "$admin/admin/customers" | field id)
key=$(call -X POST "$admin/admin/customers/$customer/keys" | field key)
before=$(received)

echo "A customer with $LIMIT requests a month sends traffic through three gateways."
echo
# One client per gateway. It prints each answer: the backend's name, or an error. It stops
# when its gateway does.
for i in 0 1 2; do
  curl -sN --fail-early --max-time 10 -H "X-API-Key: $key" \
    "${gateways[$i]}/?sleep=100ms&n=[1-1000]" >"$answers/$i" 2>/dev/null &
  clients+=($!)
done

count() { cat "$answers"/* | grep -c "$1" || true; } # grep fails when it counts 0
refused=0
for second in $(seq 1 60); do
  sleep 1
  served=$(count '^backend')
  refused=$(count '"error"')
  printf '%3ds   served %3d   refused %3d\n' "$second" "$served" "$refused"
  if [ -z "$killed" ] && [ "$served" -ge $((LIMIT / 3)) ]; then
    echo "       killing gateway2"
    killed=yes
    docker compose --progress quiet kill gateway2
  fi
  [ "$refused" -lt 20 ] || break
done
kill "${clients[@]}" 2>/dev/null || true
wait "${clients[@]}" 2>/dev/null || true
clients=()
if [ -z "$killed" ] || [ "$refused" -lt 20 ]; then
  echo "The quota was not used up within a minute." >&2
  exit 1
fi

sleep 3 # usage is written every second
served=$(($(received) - before))
billed=$(call "$admin/admin/customers/$customer/usage" | field used)

echo "       starting gateway2 again"
docker compose --progress quiet start gateway2
killed=
curl -fsS --retry 30 --retry-delay 1 --retry-all-errors --max-time 5 -o /dev/null "$admin2/readyz" 2>/dev/null
status=$(curl -s --max-time 10 -o /dev/null -w '%{http_code}' -H "X-API-Key: $key" "${gateways[1]}/")

echo
echo "Monthly limit             $LIMIT"
echo "Received by the backends  $served"
echo "Billed                    $billed"
echo "gateway2 now answers      $status"
echo
if [ "$served" -gt "$LIMIT" ]; then
  echo "FAILED: the customer got more than the limit." >&2
  exit 1
fi
echo "The quota held."
if [ "$billed" -lt "$served" ]; then
  echo "$((served - billed)) requests were not billed: gateway2 had served them after its last write"
  echo "to Postgres, and lost them in the crash."
fi
