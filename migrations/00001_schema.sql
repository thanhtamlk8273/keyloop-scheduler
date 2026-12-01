-- +goose Up
-- Schema for the Unified Service Scheduler.
-- Decision references (Dn) point to DECISIONS.md.

CREATE EXTENSION IF NOT EXISTS btree_gist; -- lets GiST exclusion constraints use "=" on uuid/smallint (D1)

-- Enumerated vocabularies (D12): typos are rejected by the database.
CREATE TYPE skill              AS ENUM ('GENERAL', 'BRAKES', 'ALIGNMENT', 'EV_HV');
CREATE TYPE bay_capability     AS ENUM ('ALIGNMENT_RIG', 'EV_SAFE');
CREATE TYPE appointment_status AS ENUM ('CONFIRMED', 'CANCELLED');
CREATE TYPE cancelled_by       AS ENUM ('CUSTOMER', 'DEALERSHIP');

-- Range of wall-clock times, used to stop bookable segments overlapping (D3).
CREATE TYPE timerange AS RANGE (subtype = time);

CREATE TABLE dealership (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name             text NOT NULL,
    address          text NOT NULL,
    timezone         text NOT NULL,                                          -- IANA name, e.g. 'Europe/London' (D5)
    buffer_minutes   int  NOT NULL DEFAULT 10 CHECK (buffer_minutes >= 0),   -- (D2)
    min_lead_minutes int  NOT NULL DEFAULT 60 CHECK (min_lead_minutes >= 0)  -- (D8)
);

-- Bookable hours as a list of local-time segments per weekday (D3).
-- weekday: 0 = Sunday ... 6 = Saturday (matches Postgres EXTRACT(DOW) and Go time.Weekday).
CREATE TABLE bookable_segment (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    dealership_id uuid     NOT NULL REFERENCES dealership (id),
    weekday       smallint NOT NULL CHECK (weekday BETWEEN 0 AND 6),
    start_local   time     NOT NULL,
    end_local     time     NOT NULL,
    CHECK (start_local < end_local),
    CONSTRAINT bookable_segment_no_overlap EXCLUDE USING gist (
        dealership_id WITH =,
        weekday WITH =,
        timerange(start_local, end_local) WITH &&
    )
);

CREATE TABLE technician (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    dealership_id uuid    NOT NULL REFERENCES dealership (id),
    name          text    NOT NULL,
    skills        skill[] NOT NULL CHECK (cardinality(skills) > 0),  -- (D12)
    UNIQUE (id, dealership_id)                                      -- target for the composite FK on appointment
);

CREATE TABLE service_bay (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    dealership_id uuid NOT NULL REFERENCES dealership (id),
    name          text NOT NULL,
    capability    bay_capability NULL,  -- NULL = general bay (D11)
    UNIQUE (id, dealership_id)
);

CREATE TABLE service_type (
    id                      uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    code                    text  NOT NULL UNIQUE,
    name                    text  NOT NULL,
    duration_minutes        int   NOT NULL CHECK (duration_minutes > 0),
    required_skill          skill NOT NULL,
    required_bay_capability bay_capability NULL  -- NULL = any bay
);

-- Which services each dealership offers (D8).
CREATE TABLE dealership_service_type (
    dealership_id   uuid NOT NULL REFERENCES dealership (id),
    service_type_id uuid NOT NULL REFERENCES service_type (id),
    PRIMARY KEY (dealership_id, service_type_id)
);

CREATE TABLE customer (
    id    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name  text NOT NULL,
    email text NOT NULL UNIQUE
);

CREATE TABLE vehicle (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id uuid NOT NULL REFERENCES customer (id),
    vin         text NOT NULL UNIQUE CHECK (length(vin) = 17),
    make        text NOT NULL,
    model       text NOT NULL,
    UNIQUE (id, customer_id)
);

CREATE TABLE appointment (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    dealership_id   uuid NOT NULL,
    customer_id     uuid NOT NULL,
    vehicle_id      uuid NOT NULL,
    service_type_id uuid NOT NULL,
    technician_id   uuid NOT NULL,
    bay_id          uuid NOT NULL,

    appointment_window tstzrange NOT NULL,  -- what the customer sees: [start, start + duration)       (D2)
    blocked_window     tstzrange NOT NULL,  -- what the constraints check: [start, end + buffer)     (D2)

    status          appointment_status NOT NULL DEFAULT 'CONFIRMED',
    idempotency_key text NOT NULL UNIQUE,  -- required at the API (D13)
    request_hash    text NOT NULL,         -- detects "same key, different body" (D7)

    cancelled_by    cancelled_by NULL,     -- (D15)
    cancelled_at    timestamptz  NULL,
    cancel_reason   text         NULL,

    created_at      timestamptz NOT NULL DEFAULT now(),

    -- Relationships enforced by the database, not only the app (D8):
    -- the technician and bay belong to this dealership, the vehicle belongs to this customer,
    -- and the dealership offers this service.
    FOREIGN KEY (technician_id, dealership_id)   REFERENCES technician (id, dealership_id),
    FOREIGN KEY (bay_id, dealership_id)          REFERENCES service_bay (id, dealership_id),
    FOREIGN KEY (vehicle_id, customer_id)        REFERENCES vehicle (id, customer_id),
    FOREIGN KEY (dealership_id, service_type_id) REFERENCES dealership_service_type (dealership_id, service_type_id),

    -- Window shape (D2): non-empty, half-open [), blocked window starts with the
    -- appointment and covers it.
    CHECK (NOT isempty(appointment_window)),
    CHECK (lower_inc(appointment_window) AND NOT upper_inc(appointment_window)),
    CHECK (lower_inc(blocked_window) AND NOT upper_inc(blocked_window)),
    CHECK (lower(blocked_window) = lower(appointment_window)),
    CHECK (blocked_window @> appointment_window),

    -- Cancellation fields are all set together with status (D15).
    CHECK ((status = 'CANCELLED') = (cancelled_at IS NOT NULL)),
    CHECK ((status = 'CANCELLED') = (cancelled_by IS NOT NULL)),

    -- The double-booking guarantee (D1). Cancelled rows don't block.
    CONSTRAINT appointment_technician_excl EXCLUDE USING gist (
        technician_id WITH =, blocked_window WITH &&
    ) WHERE (status <> 'CANCELLED'),
    CONSTRAINT appointment_bay_excl EXCLUDE USING gist (
        bay_id WITH =, blocked_window WITH &&
    ) WHERE (status <> 'CANCELLED'),
    -- A vehicle can't be in two places at once. Uses the appointment window:
    -- the buffer is for the shop, not the car (D8).
    CONSTRAINT appointment_vehicle_excl EXCLUDE USING gist (
        vehicle_id WITH =, appointment_window WITH &&
    ) WHERE (status <> 'CANCELLED')
);

-- Day loads for booking, availability and the advisor view (D18, D19).
CREATE INDEX appointment_dealership_start_idx ON appointment (dealership_id, lower(appointment_window));

-- +goose Down
DROP TABLE appointment;
DROP TABLE vehicle;
DROP TABLE customer;
DROP TABLE dealership_service_type;
DROP TABLE service_type;
DROP TABLE service_bay;
DROP TABLE technician;
DROP TABLE bookable_segment;
DROP TABLE dealership;
DROP TYPE timerange;
DROP TYPE cancelled_by;
DROP TYPE appointment_status;
DROP TYPE bay_capability;
DROP TYPE skill;
