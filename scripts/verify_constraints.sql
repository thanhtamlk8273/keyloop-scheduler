-- Slice 1 sanity checks: seed shape + every constraint rejects what it should.
-- Each negative test runs in a savepoint and prints PASS when Postgres rejects it.
\set ON_ERROR_STOP 0
\pset footer off

\echo '--- Seed summary per dealership (past 28 days, utilisation = booked tech-minutes / bookable tech-minutes)'
WITH bookable AS (
  SELECT d.id, d.name,
         SUM(EXTRACT(EPOCH FROM (s.end_local - s.start_local)) / 60) * 4 AS tech_minutes  -- 4 techs
  FROM dealership d
  JOIN generate_series(current_date - 28, current_date - 1, interval '1 day') day ON true
  JOIN bookable_segment s ON s.dealership_id = d.id AND s.weekday = EXTRACT(DOW FROM day)
  GROUP BY d.id, d.name
), booked AS (
  SELECT a.dealership_id,
         SUM(EXTRACT(EPOCH FROM upper(a.appointment_window) - lower(a.appointment_window)) / 60)
           FILTER (WHERE status = 'CONFIRMED') AS minutes,
         COUNT(*) FILTER (WHERE status = 'CANCELLED' AND cancelled_by = 'CUSTOMER')   AS cancel_customer,
         COUNT(*) FILTER (WHERE status = 'CANCELLED' AND cancelled_by = 'DEALERSHIP') AS cancel_dealership,
         COUNT(*) AS total
  FROM appointment a
  WHERE lower(a.appointment_window) < current_date AND lower(a.appointment_window) >= current_date - 28
  GROUP BY a.dealership_id
)
SELECT b.name, round(k.minutes / b.tech_minutes, 2) AS utilisation,
       k.total AS appts, k.cancel_customer, k.cancel_dealership
FROM bookable b JOIN booked k ON k.dealership_id = b.id
ORDER BY utilisation DESC;

\echo '--- Future appointments (next 14 days) per dealership'
SELECT d.name, COUNT(*) FROM appointment a JOIN dealership d ON d.id = a.dealership_id
WHERE lower(a.appointment_window) >= now() GROUP BY d.name ORDER BY 2 DESC;

\echo '--- Spot check: Lotus Bay times are local 08:00-17:30 (Asia/Ho_Chi_Minh)'
SELECT MIN((lower(appointment_window) AT TIME ZONE 'Asia/Ho_Chi_Minh')::time) AS earliest_local,
       MAX((upper(appointment_window) AT TIME ZONE 'Asia/Ho_Chi_Minh')::time) AS latest_end_local
FROM appointment WHERE dealership_id = 'd0000000-0000-0000-0000-000000000004';

\echo '--- Constraint checks (expect every line to say PASS)'
CREATE TEMP TABLE results (test text, outcome text);

CREATE OR REPLACE FUNCTION pg_temp.expect_reject(test text, stmt text) RETURNS void AS $$
BEGIN
  BEGIN
    EXECUTE stmt;
    INSERT INTO results VALUES (test, 'FAIL (accepted)');
  EXCEPTION WHEN others THEN
    INSERT INTO results VALUES (test, 'PASS: ' || SQLSTATE || ' ' || left(SQLERRM, 70));
  END;
END $$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION pg_temp.expect_accept(test text, stmt text) RETURNS void AS $$
DECLARE outcome text;
BEGIN
  BEGIN
    EXECUTE stmt;
    outcome := 'PASS (accepted)';
    RAISE EXCEPTION 'rollback';  -- undo the insert, keep the DB clean
  EXCEPTION WHEN others THEN
    IF SQLERRM <> 'rollback' THEN
      outcome := 'FAIL: ' || SQLSTATE || ' ' || left(SQLERRM, 70);
    END IF;
  END;
  -- Record outside the sub-block: the rollback above would otherwise undo this row too.
  INSERT INTO results VALUES (test, outcome);
END $$ LANGUAGE plpgsql;

-- Baseline: Northgate (dealership 2), tech 21 + Bay 1, far future day so no seed rows interfere.
-- Booking A = 10:00-12:00 UTC, blocked until 12:10.
CREATE TEMP TABLE base AS SELECT
  'd0000000-0000-0000-0000-000000000002'::uuid d, 'cc000000-0000-0000-0000-000000000001'::uuid c,
  'ca000000-0000-0000-0000-000000000001'::uuid v, 'ca000000-0000-0000-0000-000000000002'::uuid v2,
  '5e000000-0000-0000-0000-000000000001'::uuid s,
  '7ec00000-0000-0000-0000-000000000021'::uuid t, '7ec00000-0000-0000-0000-000000000022'::uuid t2,
  'ba000000-0000-0000-0000-000000000021'::uuid b, 'ba000000-0000-0000-0000-000000000022'::uuid b2;

CREATE OR REPLACE FUNCTION pg_temp.ins(key text, tech text, bay text, veh text, a_from text, a_to text, b_to text) RETURNS text AS $$
  SELECT format($f$INSERT INTO appointment (dealership_id, customer_id, vehicle_id, service_type_id, technician_id, bay_id,
     appointment_window, blocked_window, idempotency_key, request_hash)
     SELECT d, c, %s, s, %s, %s, tstzrange('2030-01-07 %s+00', '2030-01-07 %s+00'),
            tstzrange('2030-01-07 %s+00', '2030-01-07 %s+00'), %L, 'h' FROM base$f$,
     veh, tech, bay, a_from, a_to, a_from, b_to, key)
$$ LANGUAGE sql;

DO $$ BEGIN EXECUTE pg_temp.ins('A', 't', 'b', 'v', '10:00', '12:00', '12:10'); END $$;  -- keep booking A

SELECT FROM pg_temp.expect_reject('D1 same tech overlap (other bay, other vehicle)', pg_temp.ins('x1', 't', 'b2', 'v2', '11:00', '12:00', '12:10'));
SELECT FROM pg_temp.expect_reject('D1 same bay overlap (other tech, other vehicle)', pg_temp.ins('x2', 't2', 'b', 'v2', '11:00', '12:00', '12:10'));
SELECT FROM pg_temp.expect_reject('D1 B covers A entirely (case 5)',                 pg_temp.ins('x3', 't', 'b2', 'v2', '09:00', '13:00', '13:10'));
SELECT FROM pg_temp.expect_reject('D2 buffer: tech starts 12:05 (< 12:10)',          pg_temp.ins('x4', 't', 'b2', 'v2', '12:05', '13:00', '13:10'));
SELECT FROM pg_temp.expect_accept('D2 buffer: tech starts 12:10 (boundary ok)',      pg_temp.ins('x5', 't', 'b2', 'v2', '12:10', '13:00', '13:10'));
SELECT FROM pg_temp.expect_reject('D8 same vehicle overlap (other tech + bay)',      pg_temp.ins('x6', 't2', 'b2', 'v', '11:00', '12:00', '12:10'));
SELECT FROM pg_temp.expect_accept('D8 same vehicle at 12:00 (buffer is shop-only)',  pg_temp.ins('x7', 't2', 'b2', 'v', '12:00', '13:00', '13:10'));
SELECT FROM pg_temp.expect_reject('D7 duplicate idempotency key',                    pg_temp.ins('A', 't2', 'b2', 'v2', '14:00', '15:00', '15:10'));
SELECT FROM pg_temp.expect_reject('D2 blocked window must start with appointment',   pg_temp.ins('x8', 't2', 'b2', 'v2', '14:00', '15:00', '14:30'));
SELECT FROM pg_temp.expect_reject('D2 empty window',                                 pg_temp.ins('x9', 't2', 'b2', 'v2', '14:00', '14:00', '14:10'));
SELECT FROM pg_temp.expect_reject('D8 tech from another dealership',
  replace(pg_temp.ins('x10', 't', 'b2', 'v2', '14:00', '15:00', '15:10'), ', t,', ', ''7ec00000-0000-0000-0000-000000000011''::uuid,'));
SELECT FROM pg_temp.expect_reject('D8 vehicle not owned by customer',
  replace(pg_temp.ins('x11', 't2', 'b2', 'v2', '14:00', '15:00', '15:10'), ', v2,', ', ''ca000000-0000-0000-0000-000000000003''::uuid,'));
SELECT FROM pg_temp.expect_reject('D12 unknown skill enum',
  $q$INSERT INTO technician (dealership_id, name, skills) VALUES ('d0000000-0000-0000-0000-000000000002', 'Typo', '{EV_VH}')$q$);
SELECT FROM pg_temp.expect_reject('D3 overlapping bookable segments',
  $q$INSERT INTO bookable_segment (dealership_id, weekday, start_local, end_local) VALUES ('d0000000-0000-0000-0000-000000000002', 1, '11:00', '14:00')$q$);
SELECT FROM pg_temp.expect_reject('D15 cancelled without cancelled_by',
  $q$UPDATE appointment SET status = 'CANCELLED', cancelled_at = now() WHERE idempotency_key = 'A'$q$);

-- Cancel A properly, then the same slot must become bookable (constraints ignore CANCELLED).
UPDATE appointment SET status = 'CANCELLED', cancelled_at = now(), cancelled_by = 'CUSTOMER' WHERE idempotency_key = 'A';
SELECT FROM pg_temp.expect_accept('D1 cancelled row no longer blocks the slot',      pg_temp.ins('x12', 't', 'b', 'v', '10:00', '12:00', '12:10'));

DELETE FROM appointment WHERE idempotency_key = 'A';
SELECT * FROM results;
