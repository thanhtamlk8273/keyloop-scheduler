-- +goose Up
-- Demo seed data (D17). All dealerships, people and addresses are fictional.
-- Fixed UUIDs make the demo, curl examples and tests easy to read.
--
-- UUID scheme (last digits): dealership N = ...000N; technician/bay M at dealership N = ...00NM.

-- Dealerships: each one tells a story on the capacity dashboard (D15).
INSERT INTO dealership (id, name, address, timezone) VALUES
 ('d0000000-0000-0000-0000-000000000001', 'Harbourside Motors',    '14 Quay Street, Port Maren',     'Europe/London'),    -- constantly full
 ('d0000000-0000-0000-0000-000000000002', 'Northgate Auto Centre', '220 Northgate Road, Port Maren', 'Europe/London'),    -- healthy
 ('d0000000-0000-0000-0000-000000000003', 'Kestrel Lane Service',  '7 Kestrel Lane, Port Maren',     'Europe/London'),    -- skill mismatch (no EV tech)
 ('d0000000-0000-0000-0000-000000000004', 'Lotus Bay Motors',      '88 Lotus Bay Avenue, Lotus Bay', 'Asia/Ho_Chi_Minh'); -- other time zone, dealership cancellations

-- Bookable hours (D3), with a lunch break. 0 = Sunday (closed everywhere).
INSERT INTO bookable_segment (dealership_id, weekday, start_local, end_local)
SELECT d.id, wd, s.start_local, s.end_local
FROM dealership d
CROSS JOIN generate_series(1, 5) AS wd
CROSS JOIN (VALUES (time '08:30', time '12:00'), (time '13:00', time '17:00')) AS s (start_local, end_local)
WHERE d.timezone = 'Europe/London'
UNION ALL
SELECT d.id, 6, time '09:00', time '12:00'                      -- Saturday morning only
FROM dealership d WHERE d.timezone = 'Europe/London'
UNION ALL
SELECT d.id, wd, s.start_local, s.end_local
FROM dealership d
CROSS JOIN generate_series(1, 6) AS wd
CROSS JOIN (VALUES (time '08:00', time '12:00'), (time '13:30', time '17:30')) AS s (start_local, end_local)
WHERE d.timezone = 'Asia/Ho_Chi_Minh';

INSERT INTO service_type (id, code, name, duration_minutes, required_skill, required_bay_capability) VALUES
 ('5e000000-0000-0000-0000-000000000001', 'OIL_CHANGE',       'Oil change',       45,  'GENERAL',   NULL),
 ('5e000000-0000-0000-0000-000000000002', 'BRAKE_SERVICE',    'Brake service',    90,  'BRAKES',    NULL),
 ('5e000000-0000-0000-0000-000000000003', 'WHEEL_ALIGNMENT',  'Wheel alignment',  60,  'ALIGNMENT', 'ALIGNMENT_RIG'),
 ('5e000000-0000-0000-0000-000000000004', 'EV_BATTERY_CHECK', 'EV battery check', 120, 'EV_HV',     'EV_SAFE');

-- Every dealership offers every service. Kestrel Lane offers EV checks but has no EV tech,
-- so those requests are valid yet can never be served (the "mismatch" story).
INSERT INTO dealership_service_type (dealership_id, service_type_id)
SELECT d.id, s.id FROM dealership d CROSS JOIN service_type s;

-- Technicians: 4 per dealership. Exactly one EV-certified tech at each site except Kestrel Lane.
INSERT INTO technician (id, dealership_id, name, skills) VALUES
 ('7ec00000-0000-0000-0000-000000000011', 'd0000000-0000-0000-0000-000000000001', 'Alice Fenwick',  '{GENERAL}'),
 ('7ec00000-0000-0000-0000-000000000012', 'd0000000-0000-0000-0000-000000000001', 'Ben Okafor',     '{GENERAL,BRAKES}'),
 ('7ec00000-0000-0000-0000-000000000013', 'd0000000-0000-0000-0000-000000000001', 'Carla Mendes',   '{GENERAL,ALIGNMENT}'),
 ('7ec00000-0000-0000-0000-000000000014', 'd0000000-0000-0000-0000-000000000001', 'Dev Sharma',     '{GENERAL,EV_HV}'),
 ('7ec00000-0000-0000-0000-000000000021', 'd0000000-0000-0000-0000-000000000002', 'Ellie Hart',     '{GENERAL}'),
 ('7ec00000-0000-0000-0000-000000000022', 'd0000000-0000-0000-0000-000000000002', 'Finn Walsh',     '{GENERAL,BRAKES}'),
 ('7ec00000-0000-0000-0000-000000000023', 'd0000000-0000-0000-0000-000000000002', 'Grace Lin',      '{GENERAL,ALIGNMENT}'),
 ('7ec00000-0000-0000-0000-000000000024', 'd0000000-0000-0000-0000-000000000002', 'Hamza Ali',      '{GENERAL,EV_HV}'),
 ('7ec00000-0000-0000-0000-000000000031', 'd0000000-0000-0000-0000-000000000003', 'Isla Murray',    '{GENERAL}'),
 ('7ec00000-0000-0000-0000-000000000032', 'd0000000-0000-0000-0000-000000000003', 'Jack Dunn',      '{GENERAL,BRAKES}'),
 ('7ec00000-0000-0000-0000-000000000033', 'd0000000-0000-0000-0000-000000000003', 'Kemi Adeyemi',   '{GENERAL,ALIGNMENT}'),
 ('7ec00000-0000-0000-0000-000000000034', 'd0000000-0000-0000-0000-000000000003', 'Liam Byrne',     '{GENERAL,BRAKES}'),
 ('7ec00000-0000-0000-0000-000000000041', 'd0000000-0000-0000-0000-000000000004', 'Minh Tran',      '{GENERAL}'),
 ('7ec00000-0000-0000-0000-000000000042', 'd0000000-0000-0000-0000-000000000004', 'Ngoc Pham',      '{GENERAL,BRAKES}'),
 ('7ec00000-0000-0000-0000-000000000043', 'd0000000-0000-0000-0000-000000000004', 'Quang Le',       '{GENERAL,ALIGNMENT}'),
 ('7ec00000-0000-0000-0000-000000000044', 'd0000000-0000-0000-0000-000000000004', 'Thao Vo',        '{GENERAL,EV_HV}');

-- Bays: 2 general, 1 alignment rig, 1 EV-safe at every dealership.
INSERT INTO service_bay (id, dealership_id, name, capability)
SELECT ('ba000000-0000-0000-0000-0000000000' || n || m)::uuid,
       ('d0000000-0000-0000-0000-00000000000' || n)::uuid,
       b.name, b.capability::bay_capability
FROM generate_series(1, 4) AS n
CROSS JOIN (VALUES (1, 'Bay 1', NULL), (2, 'Bay 2', NULL),
                   (3, 'Alignment Bay', 'ALIGNMENT_RIG'), (4, 'EV Bay', 'EV_SAFE')) AS b (m, name, capability);

-- Demo customers, used in the curl examples and the demo client.
INSERT INTO customer (id, name, email) VALUES
 ('cc000000-0000-0000-0000-000000000001', 'Olivia Grant', 'olivia.grant@example.com'),
 ('cc000000-0000-0000-0000-000000000002', 'Pham Thu Ha',  'thu.ha@example.com');
INSERT INTO vehicle (id, customer_id, vin, make, model) VALUES
 ('ca000000-0000-0000-0000-000000000001', 'cc000000-0000-0000-0000-000000000001', 'WVWZZZ1KZAW000001', 'Volkswagen', 'Golf'),
 ('ca000000-0000-0000-0000-000000000002', 'cc000000-0000-0000-0000-000000000001', '5YJ3E1EA7KF000002', 'Tesla',      'Model 3'),
 ('ca000000-0000-0000-0000-000000000003', 'cc000000-0000-0000-0000-000000000002', 'JTDKB20U093000003', 'Toyota',     'Prius');

-- History customers: one per (dealership, technician) so history rows never overlap per vehicle.
INSERT INTO customer (id, name, email)
SELECT ('cc000000-0000-0000-0000-0000000001' || n || m)::uuid,
       'History Customer ' || n || m, 'history' || n || m || '@example.com'
FROM generate_series(1, 4) n CROSS JOIN generate_series(1, 4) m;
INSERT INTO vehicle (id, customer_id, vin, make, model)
SELECT ('ca000000-0000-0000-0000-0000000001' || n || m)::uuid,
       ('cc000000-0000-0000-0000-0000000001' || n || m)::uuid,
       'HISTVIN0000000' || n || m || '0', 'Ford', 'Focus'
FROM generate_series(1, 4) n CROSS JOIN generate_series(1, 4) m;

-- Appointment history from 28 days ago to 14 days ahead, so the dashboard shows
-- meaningful numbers on first run and Harbourside's upcoming days are nearly full.
-- In history, technician M always works in bay M, doing a service matching their skills.
-- A deterministic hash decides which slots are filled (fill %) and which past ones
-- were cancelled (cancel %, and by whom).
WITH profile (n, fill_pct, cancel_pct, cancel_by) AS (
    VALUES (1, 95, 5, 'CUSTOMER'), (2, 75, 5, 'CUSTOMER'),
           (3, 30, 5, 'CUSTOMER'), (4, 65, 15, 'DEALERSHIP')
),
tech_service (n, m, service_id) AS (
    SELECT n, m, CASE
        WHEN m = 1 THEN '5e000000-0000-0000-0000-000000000001'
        WHEN m = 2 THEN '5e000000-0000-0000-0000-000000000002'
        WHEN m = 3 THEN '5e000000-0000-0000-0000-000000000003'
        WHEN m = 4 AND n = 3 THEN '5e000000-0000-0000-0000-000000000002'  -- Kestrel's tech 4 does brakes
        ELSE '5e000000-0000-0000-0000-000000000004'
    END::uuid
    FROM generate_series(1, 4) n CROSS JOIN generate_series(1, 4) m
),
slot AS (
    SELECT p.n, ts.m, ts.service_id, d.id AS dealership_id, d.timezone, d.buffer_minutes,
           st.duration_minutes, day::date AS day, seg.start_local AS seg_start, k,
           p.fill_pct, p.cancel_pct, p.cancel_by,
           (day::date + seg.start_local)
             + make_interval(mins => k * (st.duration_minutes + d.buffer_minutes)) AS local_start,
           (day::date + seg.end_local) AS local_seg_end
    FROM profile p
    JOIN dealership d ON d.id = ('d0000000-0000-0000-0000-00000000000' || p.n)::uuid
    JOIN tech_service ts ON ts.n = p.n
    JOIN service_type st ON st.id = ts.service_id
    CROSS JOIN generate_series(current_date - 28, current_date + 14, interval '1 day') AS day
    JOIN bookable_segment seg ON seg.dealership_id = d.id
                             AND seg.weekday = EXTRACT(DOW FROM day)
    CROSS JOIN generate_series(0, 20) AS k
),
kept AS (
    SELECT *,
           abs(hashtext('fill' || n || m || day || seg_start || k)) % 100   AS fill_roll,
           abs(hashtext('cancel' || n || m || day || seg_start || k)) % 100 AS cancel_roll
    FROM slot
    WHERE local_start + make_interval(mins => duration_minutes) <= local_seg_end  -- must fit the segment (D3)
)
INSERT INTO appointment (dealership_id, customer_id, vehicle_id, service_type_id, technician_id, bay_id,
                         appointment_window, blocked_window, status, idempotency_key, request_hash,
                         cancelled_by, cancelled_at, created_at)
SELECT dealership_id,
       ('cc000000-0000-0000-0000-0000000001' || n || m)::uuid,
       ('ca000000-0000-0000-0000-0000000001' || n || m)::uuid,
       service_id,
       ('7ec00000-0000-0000-0000-0000000000' || n || m)::uuid,
       ('ba000000-0000-0000-0000-0000000000' || n || m)::uuid,
       tstzrange(local_start AT TIME ZONE timezone,
                 (local_start + make_interval(mins => duration_minutes)) AT TIME ZONE timezone),
       tstzrange(local_start AT TIME ZONE timezone,
                 (local_start + make_interval(mins => duration_minutes + buffer_minutes)) AT TIME ZONE timezone),
       CASE WHEN cancelled THEN 'CANCELLED' ELSE 'CONFIRMED' END::appointment_status,
       'seed-' || n || m || '-' || day || '-' || seg_start || '-' || k,  -- segments restart k, so include seg_start
       'seed',
       CASE WHEN cancelled THEN cancel_by::cancelled_by END,
       CASE WHEN cancelled THEN (local_start AT TIME ZONE timezone) - interval '1 day' END,
       (local_start AT TIME ZONE timezone) - interval '3 days'
FROM (
    SELECT *, (day < current_date AND cancel_roll < cancel_pct) AS cancelled
    FROM kept
    WHERE fill_roll < fill_pct
) s;

-- +goose Down
DELETE FROM appointment;
DELETE FROM vehicle;
DELETE FROM customer;
DELETE FROM service_bay;
DELETE FROM technician;
DELETE FROM dealership_service_type;
DELETE FROM service_type;
DELETE FROM bookable_segment;
DELETE FROM dealership;
