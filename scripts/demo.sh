#!/usr/bin/env bash
# Walks through the key scenarios against a running server (make up), then generates some
# background traffic so the Grafana dashboard has data. Requires curl, jq, uuidgen.
set -euo pipefail
API=${API:-http://localhost:8080/api/v1}

HARBOURSIDE=d0000000-0000-0000-0000-000000000001   # constantly full
NORTHGATE=d0000000-0000-0000-0000-000000000002     # healthy
KESTREL=d0000000-0000-0000-0000-000000000003       # no EV technician
LOTUS=d0000000-0000-0000-0000-000000000004         # Asia/Ho_Chi_Minh
OIL=5e000000-0000-0000-0000-000000000001
EV=5e000000-0000-0000-0000-000000000004
OLIVIA=cc000000-0000-0000-0000-000000000001
GOLF=ca000000-0000-0000-0000-000000000001
TESLA=ca000000-0000-0000-0000-000000000002
THU_HA=cc000000-0000-0000-0000-000000000002
PRIUS=ca000000-0000-0000-0000-000000000003

# Next weekday that is at least 2 days out (inside the lead time and the seeded 14-day window).
DAY=$(python3 -c "import datetime as d;x=d.date.today()+d.timedelta(days=2)
while x.weekday()>=5: x+=d.timedelta(days=1)
print(x)")

step() { printf '\n\033[1;34m== %s\033[0m\n' "$*"; }
book() { # key customer vehicle dealership service start
  curl -s -w '\nHTTP %{http_code}\n' -X POST "$API/appointments" -H 'Content-Type: application/json' -H "Idempotency-Key: $1" \
    -d "{\"customerId\":\"$2\",\"vehicleId\":\"$3\",\"dealershipId\":\"$4\",\"serviceTypeId\":\"$5\",\"start\":\"$6\"}"
}
pretty() { sed '$d' | jq -c "${1:-.}"; }

step "Availability for an oil change at Northgate on $DAY (start ranges, no fixed grid)"
curl -s "$API/dealerships/$NORTHGATE/availability?serviceTypeId=$OIL&date=$DAY" | jq -c '.ranges[] | [.earliestStartLocal, .latestStartLocal]'
START=$(curl -s "$API/dealerships/$NORTHGATE/availability?serviceTypeId=$OIL&date=$DAY" | jq -r '.ranges[-1].earliestStart')

step "Book the first open slot of the last range ($START). Expect 201"
KEY=$(uuidgen)
book "$KEY" $OLIVIA $GOLF $NORTHGATE $OIL "$START" | tee /tmp/demo_book.txt | pretty '{id, status, technician: .technician.name, bay: .bay.name, window: .window.startLocal}'
tail -1 /tmp/demo_book.txt
ID=$(sed '$d' /tmp/demo_book.txt | jq -r .id)

step "Retry with the same Idempotency-Key (lost response). Expect 200 and the same id"
book "$KEY" $OLIVIA $GOLF $NORTHGATE $OIL "$START" | tail -1

step "Same key, different body. Expect 422 IDEMPOTENCY_KEY_REUSED"
book "$KEY" $OLIVIA $GOLF $NORTHGATE $OIL "${DAY}T16:00:00Z" | pretty '.error'

step "Same vehicle, overlapping time, new key. Expect 409 VEHICLE_ALREADY_BOOKED"
book "$(uuidgen)" $OLIVIA $GOLF $NORTHGATE $OIL "$START" | pretty '.error'

step "EV battery check at Kestrel Lane (offers EV, has no EV technician). Expect 409 with no suggestions"
book "$(uuidgen)" $OLIVIA $TESLA $KESTREL $EV "${DAY}T10:00:00Z" | pretty '{error, suggestions: .details.suggestions}'

step "Lotus Bay is in Asia/Ho_Chi_Minh (UTC+7): book its earliest open slot, shown in local time and UTC"
LOTUS_START=$(curl -s "$API/dealerships/$LOTUS/availability?serviceTypeId=$OIL&date=$DAY" | jq -r '.ranges[0].earliestStartLocal')
book "$(uuidgen)" $THU_HA $PRIUS $LOTUS $OIL "$LOTUS_START" | pretty '{status, window}'

step "Cancel the Northgate booking (dealership-initiated). The slot is freed immediately"
curl -s -X POST "$API/appointments/$ID/cancel" -H 'Content-Type: application/json' -d '{"cancelledBy":"DEALERSHIP","reason":"technician off sick"}' | jq -c '{status, cancellation}'

step "Race: 20 simultaneous EV bookings for the same slot at Northgate (one EV tech, one EV bay)"
EV_START=$(curl -s "$API/dealerships/$NORTHGATE/availability?serviceTypeId=$EV&date=$DAY" | jq -r '.ranges[0].earliestStart')
for i in $(seq 1 20); do
  # each request uses a different (seeded history) vehicle so only the technician/bay can conflict
  n=$(( (i % 4) + 1 )); m=$(( ((i / 4) % 4) + 1 ))
  ( book "$(uuidgen)" cc000000-0000-0000-0000-0000000001$n$m ca000000-0000-0000-0000-0000000001$n$m $NORTHGATE $EV "$EV_START" | tail -1 ) &
done | sort | uniq -c
wait

step "Background traffic for the dashboard (Harbourside is nearly full, so many NO_AVAILABILITY)"
# Rotate through the 16 seeded history vehicles so requests compete for technicians and
# bays, not for the same car. Times are random within the working day (lunch-time ones are
# rejected as OUTSIDE_BOOKABLE_HOURS, which is realistic noise).
for i in $(seq 1 80); do
  D=$(( RANDOM % 4 + 1 )); H=$(( RANDOM % 8 + 8 )); M=$(( (RANDOM % 4) * 15 ))
  n=$(( RANDOM % 4 + 1 )); m=$(( RANDOM % 4 + 1 ))
  book "$(uuidgen)" cc000000-0000-0000-0000-0000000001$n$m ca000000-0000-0000-0000-0000000001$n$m \
    d0000000-0000-0000-0000-00000000000$D $OIL "$(printf '%sT%02d:%02d:00Z' "$DAY" $H $M)" >/dev/null &
  if (( i % 10 == 0 )); then wait; fi
done
wait
echo "Done. Dashboard: http://localhost:3000  ·  API docs: http://localhost:8080/docs  ·  Demo client: http://localhost:8080/demo/"
