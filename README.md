# Unified Service Scheduler

Keyloop technical assessment, **Scenario A**: a backend that books vehicle service
appointments. A booking needs a qualified technician and a capable service bay, both
free for the whole job, and two customers can never get the same one.

- **Backend:** Go, REST API, PostgreSQL.
- **Client layer (stubbed):** OpenAPI spec with Swagger UI, a curl demo script, and a small demo web page.
- **Design decisions:** every choice, rejected alternative and review finding is in [DECISIONS.md](DECISIONS.md).

## Quick start

Requirements: **Docker** (with Compose). To run tests: **Go 1.27+**. For the demo script: `curl`, `jq`, `uuidgen`.

```sh
make up      # build and start app + Postgres + Prometheus + Grafana, seeded with demo data
make demo    # optional: curl walkthrough of the key scenarios + background traffic
make down    # stop (keeps data);  make reset  wipes the database and re-seeds
```

Then open:

| URL | What |
|---|---|
| http://localhost:8080/demo/ | Demo client: book, see suggestions, cancel |
| http://localhost:8080/docs | API docs (Swagger UI; loads its assets from unpkg.com) |
| http://localhost:3000 | Grafana dashboard (anonymous view; admin / admin) |
| http://localhost:9090 | Prometheus |

`make help` lists every target.

## Tests

```sh
make test        # all tests (unit + integration against real Postgres via testcontainers), with -race
make test-unit   # pure unit tests only, no Docker needed
make test-race   # the concurrency suite R1–R11, 20 runs each, with -race
make verify-db   # SQL sanity checks of the constraints against the compose database
```

Integration tests start their own Postgres container, so Docker must be running. On Colima,
the Makefile sets the needed socket variables.

What the tests cover:
- **Double-booking under concurrency** (`internal/integration/race_test.go`): last slot, buffer
  boundary, cancel vs book, same Idempotency-Key, and overlap rejected by the database even when
  rows are inserted with raw SQL.
- **Availability math** (`internal/schedule`): free-interval subtraction, union, intersection.
- **Booking rules and the HTTP API** (`internal/integration`): validation, errors, suggestions, idempotent retry.

## API

Base path `/api/v1`. Full contract: [`api/openapi.yaml`](api/openapi.yaml), or http://localhost:8080/docs.

| Method & path | Purpose |
|---|---|
| `POST /appointments` | Book (requires an `Idempotency-Key` header) |
| `GET /appointments/{id}` | Get one appointment |
| `POST /appointments/{id}/cancel` | Cancel (`cancelledBy`: `CUSTOMER` or `DEALERSHIP`) |
| `GET /dealerships` | List dealerships |
| `GET /dealerships/{id}/service-types` | Services offered |
| `GET /dealerships/{id}/availability?serviceTypeId=&date=` | Open start times on a date |
| `GET /dealerships/{id}/appointments?date=` | Advisor day view |
| `GET /customers/{id}/vehicles` | A customer's vehicles |

Operational: `/healthz`, `/readyz`, `/metrics`.

## How double-booking is prevented

The guarantee lives in PostgreSQL, not in application code: exclusion constraints reject any
two active appointments that share a technician (or bay, or vehicle) with overlapping time.
The service picks a technician and bay and inserts; if a concurrent booking wins the race, the
insert fails and the service tries another candidate. See D1 in [DECISIONS.md](DECISIONS.md)
and `migrations/00001_schema.sql`.

## Configuration

Environment variables (defaults in brackets): `DATABASE_URL`, `PORT` [8080], `LOG_LEVEL` [info],
`MIGRATE_ON_START` [true], `DB_MAX_CONNS` [20], `REQUEST_TIMEOUT_SECONDS` [10],
`BOOKING_HORIZON_DAYS` [90], `SUGGESTION_HORIZON_DAYS` [7], `SUGGESTION_COUNT` [3],
`BOOKING_MAX_ATTEMPTS` [5], `OTEL_EXPORTER` [none]: `none`, `stdout` (spans printed as JSON)
or `otlp` (endpoint from `OTEL_EXPORTER_OTLP_ENDPOINT`).

## Repository layout

```
cmd/server/          entry point, configuration, graceful shutdown
internal/http/       routes, JSON, middleware
internal/booking/    booking rules: validate, pick technician + bay, retry
internal/schedule/   pure interval math for availability (no database)
internal/store/      SQL via pgx
internal/integration/ integration and race tests (testcontainers)
migrations/          schema (goose) and seed data
api/                 OpenAPI spec
web/demo/            demo client (static HTML + JS)
deploy/              Prometheus and Grafana config
```

## AI Collaboration Narrative

_To be added._
