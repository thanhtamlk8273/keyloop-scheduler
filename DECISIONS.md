# Decision Log

Running record of design decisions, alternatives considered, and how each was reached
(including where the human reviewer redirected or corrected the AI). Feeds the System
Design Document and the AI Collaboration Narrative.

Scenario: **A — Unified Service Scheduler**, backend implementation.

---

## Problem framing (agreed 2026-12-01)

- The user has already chosen the dealership; we search inside that one dealership only.
  Distance-based dealership recommendation is out of scope.
- "Qualified technician" = technician has the skill required by the service type (binary).
  Experience/seniority is not a requirement; at most a tie-breaker.
- Technicians are not priced individually. Customers pay per service (menu price or
  labour rate x standard hours), so technician choice does not affect price. Pricing is out of scope.
- The system auto-assigns the technician and bay. Customers do not pick technicians.

**How we got here:** the initial framing included distance to dealership and technician
experience. Re-reading the brief ("a specific vehicle, service type, and dealership")
showed the dealership is an input, which shrinks the problem to a two-resource
availability check inside one dealership.

---

## D1: Preventing double-booking (agreed 2026-12-01)

**Decision**
- PostgreSQL is the system of record.
- Double-booking is prevented by **exclusion constraints** (`btree_gist`):
  - `EXCLUDE USING gist (technician_id WITH =, time_range WITH &&) WHERE (status <> 'CANCELLED')`
  - the same constraint on `bay_id`.
- Booking is a **single atomic request**: find candidates → insert in a transaction →
  on constraint violation try the next candidate → if none remain, return "no availability".
- **No confirmation/hold step** is implemented.

**Alternatives considered**
- *Locking in application memory:* rejected. It breaks with more than one server instance.
- *Redis distributed lock or TTL hold as the only guarantee:* rejected as the sole
  mechanism. It is advisory (writers that bypass it can still double-book), a key can be
  lost on async-replication failover, and a stall between "deadline check" and "commit"
  can outlive the TTL.
- *Redis TTL hold + exclusion constraint:* valid design for a "review, then confirm"
  flow. Redis provides the UX (hold the offer, auto-release), and the constraint provides
  correctness. **Deferred:** the brief does not require a confirmation step.

**Future extension (for the design doc)**
If a confirmation flow is added: request → offer (Redis hold, TTL) → confirm (insert).
The server-side deadline must be shorter than the Redis TTL, and the server must never
insert after its own deadline. The exclusion constraint stays underneath as the final guarantee.

**How we got here**
1. AI proposed constraint-only and argued against Redis.
2. Reviewer challenged this: Redis locking is common and well-tooled, Postgres locking can
   be heavy, and the reviewer wanted users to "think before accepting", which needs a timed
   hold. The reviewer proposed the server-deadline < TTL rule.
3. AI conceded the hold use case and identified the one remaining gap: a stall between
   the check and the commit.
4. Reviewer concluded both layers are needed, each with a separate job, then scoped Redis
   out because the brief does not require confirmation.

AI bias noted: the AI's first answer assumed a single-step flow without saying so, and
argued from that unstated assumption.

---

## D2: Overlap rule and buffer between jobs (agreed 2026-12-01)

**Decision**
- Two windows clash iff `A.start < B.end AND B.start < A.end` on half-open `[start, end)`
  ranges, which is the standard interval-intersection check. The same definition is used
  in the app logic, the SQL availability query and the exclusion constraint (Postgres
  `tstzrange` defaults to `[)`).
- Each appointment stores two ranges:
  - **appointment window** `[start, end)`: what the customer sees; `end = start + service duration`.
  - **blocked window** `[start, end + buffer)`: what the exclusion constraints check.
- `buffer` defaults to 10 minutes and is configurable per dealership. It applies to both
  technician and bay, and the database guarantees it (not just the app).
- Invalid windows (zero-length or negative) are rejected.

**Pitfalls this avoids**
- A naive "is either endpoint inside A" check misses B fully covering A.
- `<=` at boundaries rejects legitimate back-to-back bookings.
- An app check and the DB constraint using different boundary rules makes the search
  offer slots that the insert then rejects.

**Test cases:** all 8 relative positions of B vs A; with a 10:00–12:00 booking and a
10-minute buffer, 12:10 is accepted and 12:05 is rejected; zero/negative windows are rejected.

**Out of scope:** rules over sequences of jobs (e.g. "no more than 2 consecutive bookings").
An exclusion constraint compares rows pairwise, so this needs app-level logic. Noted as future work.

**How we got here:** AI laid out the 8 cases and the boundary ambiguity. Reviewer
recognised it as standard interval intersection and proposed a mandatory rest period
between jobs, which settles the boundary question and models real shop practice.

---

## D3: Bookable hours (agreed 2026-12-01)

**Model**
- **Operating hours:** when the dealership is open. Informational only.
- **Bookable hours:** when the shop accepts work, configured per dealership per weekday
  as a **list of segments**, e.g. Mon `[08:30–12:00, 13:00–17:00]`. This leaves room for
  preparation and wind-down, and models the lunch break. A day with no segments is closed.
- **Appointment window:** must lie **entirely inside a single segment** on one day.
  The buffer may run past the segment end (nothing follows it).

**Assumptions**
- All technicians work the dealership's bookable hours. There are no individual
  technician shifts (future work).
- Bays are available whenever bookable hours apply.
- No job spans lunch, closing time or multiple days.
- Bookable hours are dealership-local time (see the time zone item).
- The **whole** appointment must fit, not just its start. Confirmed by the reviewer.
  No overtime: allowing a planned overrun is a business policy (an advisor override or a
  per-dealership "allow N minutes past segment end" flag). It is future work, added by
  loosening the fit check. Actual on-the-day overruns (job takes longer than estimated)
  are operational, outside the scheduler. The buffer gives a little slack.

**Trade-off accepted:** a job longer than the longest segment (e.g. 4h) cannot be booked.
This is fine for routine servicing. **Cheap to add later:** allowing a job to pause over lunch
only changes how the blocked range is computed (split into pieces). The schema and the
overlap rule stay the same.

**How we got here:** AI proposed opening hours plus per-technician shifts. Reviewer
simplified this: distinguish opening hours from the narrower hours in which jobs are
accepted, drop per-technician shifts (use bookable hours instead), and add the lunch break.
AI flagged a naming clash ("service window" was being used for two different things) and
proposed the terms above.

---

## D4: Bay capabilities, tag matching and resource selection (agreed 2026-12-01)

**Decision**
- Bays carry **capability tags** (e.g. `ALIGNMENT_RIG`, `EV_SAFE`, `MOT_LANE`, `HEAVY_LIFT`),
  mirroring technician **skill tags**.
- A service type declares a required technician skill and an optional required bay
  capability. No bay requirement means any bay qualifies.
- Tags serve two purposes:
  - **Filter:** the resource has the required tag (feasibility).
  - **Rank:** the resource has the fewest *other* tags, so the least specialised goes first (preference).
    This keeps rare resources (the only alignment bay, the only EV-certified technician) free
    for the jobs that need them. The same rule applies to technicians and bays.
- The booking algorithm has three phases:
  1. **Filter:** qualified technicians and capable bays that are free for the blocked window
     and inside bookable hours.
  2. **Score:** order the candidates by least specialised.
  3. **Bind:** insert in a transaction. On an exclusion-constraint violation, try the next
     candidate pair. If none are left, return "no availability".
- The technician and bay must be free for the **same** window. Pair selection happens
  inside one transaction.

**Alternatives considered**
- *All bays generic:* rejected. It allows bookings that can't physically be done.
- *A fixed bay-type enum:* rejected. A bay can only have one type, but real bays
  often serve several purposes.

**Prior art:** the Kubernetes scheduler uses the same pattern: node labels and
selectors (filter), scoring plugins (rank), binding with optimistic concurrency (bind,
retry on conflict). Taints and tolerations are the hard version of our soft
"least specialised first" rule. In scheduling theory this is resource-constrained
scheduling or skill-based routing. We do not claim this matches any specific
dealership product's internals.

**Future:** smarter scoring (load balancing across technicians, experience, customer
preference); hard reservations ("taints") for rare resources.

**How we got here:** AI raised bay capabilities as an unstated constraint and proposed tags
that mirror skills. Reviewer connected it to how tags are used in cloud tooling. AI pointed
to the Kubernetes scheduler as the closer analogy. Reviewer's takeaway: tags give both the
ability to filter and the ability to rank and pick.

---

## D5: Time zones (agreed 2026-12-01)

**Principle:** store and compare each kind of time where it makes sense.

| Kind of time | Example | Stored as |
|---|---|---|
| **Rule** (recurring, wall-clock) | Bookable hours "Mon 08:30–12:00" | Local time + the dealership's IANA zone (e.g. `Europe/London`) |
| **Event** (a specific moment) | Appointment start and end | UTC instant (`timestamptz`) |

**Comparisons**
- Event vs event (overlap, exclusion constraint): **in UTC**. No conversion needed.
- Event vs rule (does it fit bookable hours?): convert the event to **dealership-local time**,
  find the local weekday, then check against that day's segments.

**API**
- Requests take ISO 8601 with an offset. A time without an offset is rejected (it's ambiguous).
- Responses return each time as both a UTC instant and dealership-local time with offset,
  plus the zone name.
- **Display default is dealership-local time, labelled with the zone.** The appointment
  happens at the dealership, so its clock is the one the customer acts on, even when
  they book from another country. Converting to device time is optional and up to the client.
  (Like airlines showing times in each airport's local time.)

**Why a named zone, not a fixed offset:** daylight saving time. Storing "08:30" as a fixed
UTC offset would shift opening hours by an hour for half the year.

**Edge cases:** clock-change nights (a missing or repeated hour) fall outside daytime bookable
hours in practice. Documented, not specially handled.

**Tests:** a summer (DST) date, a non-UTC dealership, and a request whose UTC date or weekday
differs from its local one.

**How we got here:** AI explained the rule-vs-event split. Reviewer generalised it to
"rules only make sense locally; data moving between systems is UTC". AI refined who
"local" refers to: the event's location, not the viewer. Reviewer questioned that
"local" literally suggests the customer. Resolved: local time belongs to the place where
the event happens, so for a physical appointment it is the dealership's clock.

---

## D6: When the requested slot is unavailable (agreed 2026-12-01)

**Decision**
- Every booking request names **one specific start time**. There are no flexible requests
  ("any time Tuesday").
- If no technician and bay pair fits, return **409 Conflict** with `NO_AVAILABILITY` and up to
  **3 suggested start times**.
- Suggestions are **hints only, not reserved.** To get the slot, the client submits a new
  booking with that exact time, and it goes through the full check again. Someone else
  may take it in the meantime. The exclusion constraint still guarantees correctness
  (consistent with D1: no holds).
- ~~Search: step forward from the requested time in **15-minute increments**, skip times
  outside bookable hours, stop after **3 hits or 7 days**. All three values are configurable.~~ **Superseded by D19:**
  suggestions come from free start ranges, with no grid. Still max 3 suggestions, 7-day horizon.
- It reuses the same filter step as booking (D4). There is no separate algorithm.

**Superseded by D14:** availability endpoint is now in scope.
~~**Out of scope / future:** a standalone `GET /availability` (calendar view of open slots
for a day or week). It is cheap to add because it shares the same filter logic.~~

**How we got here:** reviewer chose reject-by-default as matching the input shape,
with a bare-minimum "show other time slots". AI proposed putting the suggestions in the
409 body. Reviewer confirmed that suggestions are optional and must be booked explicitly.

---

## D7: Idempotent booking (agreed 2026-12-01)

**Problem:** the booking succeeds but the response is lost, and the client retries. The
second request may pick a different technician or bay, so the exclusion constraints don't
catch it, and the customer ends up with two appointments.

**Decision:** an `Idempotency-Key` request header (a client-generated unique ID per
booking attempt), stored on `appointment` with a unique index.
- Same key, same body: return the original appointment (`200`, not `201`).
- Same key, different body: `422`. This is a client bug, so we don't silently return the old booking.
- Concurrent requests with the same key: the unique index lets one win, and the other
  returns the winner's appointment.
- ~~No key: allowed but not retry-safe.~~ **Superseded by D13:** the key is required.
- Keys are not expired in this implementation. In production they would expire after about 24h.

**Alternative considered:** a vehicle-overlap exclusion constraint. It catches retries
only as a side effect and returns an error instead of the original booking. It is kept as
a separate business rule under validation, not as the retry mechanism.

**How we got here:** AI proposed the idempotency key and/or a vehicle-overlap constraint.
Reviewer chose the idempotency key as the common, explicit mechanism.

---

## D8: Request validation (agreed 2026-12-01, standard defaults)

Checks run from cheapest to deepest, failing fast:

| Layer | Checks | Response |
|---|---|---|
| Shape | Required fields present; start time is ISO 8601 **with offset** (D5) | 400 |
| Existence | Dealership, service type, customer, vehicle exist | 404 |
| Relationships | Vehicle belongs to customer; dealership offers the service type | 422 |
| Policy | Start ≥ now + **minimum lead time (1h, per-dealership config)**; start ≤ now + **horizon (90 days)**; window fits a bookable segment (D3) | 422 |
| Invariants (DB) | No overlapping appointments per technician, bay (D1) **and vehicle** | 409 |

**Assumptions**
- No authentication in scope. `customerId` is supplied in the request and checked
  against vehicle ownership. Real auth (deriving the customer from a token) is future work.
- Vehicle-overlap exclusion constraint: a vehicle can't be in two bays at once. It uses the
  appointment window, not the blocked window (the buffer is for the shop, not the car).
- The horizon also caps the suggestion search (D6).

**How we got here:** reviewer noted these are standard checks. AI applied conventional
defaults without further debate, to keep effort on the non-standard decisions.

---

## D9: Tech stack (agreed 2026-12-01)

**Language: Go.** It is a language the reviewer knows and will read and modify directly.
It suits the hard parts of this problem: concurrency tests with goroutines, explicit
code that is easy to review, first-class time zone support (`time.LoadLocation` + embedded
`time/tzdata`), and a single static binary.

| Concern | Choice | Why |
|---|---|---|
| HTTP | stdlib `net/http` (Go 1.22+ pattern routing) | Few endpoints, no framework needed. Cost: middleware is hand-wired, and the seams between our middleware are ours to get right (see Code review changes 1) |
| DB driver | pgx v5 | Range types (`tstzrange`); distinguishes exclusion (`23P01`) from unique (`23505`) violations |
| SQL | Hand-written, no ORM | The SQL is the core logic (constraints, availability query) and must stay visible |
| Migrations | goose | Plain `.sql` files, easy to review |
| Tests | `testing` + testcontainers-go | Constraints and concurrency must be tested against real Postgres, not mocks |
| Logging | `log/slog` (JSON) | Structured logs, stdlib |
| Metrics / tracing | Prometheus client + OpenTelemetry | Standard tools; feeds the observability section |
| API contract | OpenAPI 3 YAML + curl examples | Stands in for the client layer, as the brief requires |
| Run | Docker Compose (app + Postgres) | One-command start |

**Alternatives considered:** Python/FastAPI (fastest to write, free OpenAPI, but dynamic
typing puts more weight on tests); Java/Kotlin + Spring (enterprise standard, heavier); TypeScript.
Rejected an ORM (GORM) because it hides SQL and handles range types poorly. Rejected a
validation library because the D8 rules are simple enough to be clearer as plain code.

**How we got here:** reviewer shortlisted Go or Python based on being able to read and
change the code later, and chose Go as one of their working languages.

---

## D10: Scope of the client layer (agreed 2026-12-01)

The brief has no stack requirements beyond "a RESTful API and a persistent database".
The **backend is the assessed layer.** The client layer is stubbed with:
- an **OpenAPI 3 spec** + **Swagger UI** (clickable, and proves the spec matches the API)
- a **curl demo script** covering the tricky scenarios (concurrent booking, idempotent
  retry, no availability with suggestions)
- a **demo client**: a single static `index.html` + JS, no build step, served by the Go
  server at `/demo`. It is **committed to the repo** so reviewers can run what the video
  shows, but it is labelled in the README as a demo convenience outside the assessed scope.
  Built **last**, after the backend.

**Alternative considered:** keeping the demo UI local and only showing it in the video.
Rejected because reviewers couldn't reproduce what they saw.

**How we got here:** reviewer proposed a frontend for demo purposes only. AI asked
whether "backend only" meant not committing it. Reviewer chose to commit it, labelled as
demo-only.

---

## D11: Resource selection algorithm (agreed 2026-12-01; refines D4)

**Model refinements to D4**
- A bay has **exactly one capability** (single nullable column, NULL = general bay).
  Technicians keep a skills array.
- Technician and bay are each matched to the **service**, not to each other. The pair
  score is `cost(tech) + cost(bay)`, so the best pair is the best technician + the best bay,
  chosen independently. This costs O(T + B), with no pair enumeration. If a direct tech↔bay rule
  is ever added (e.g. home bays), pair enumeration would become necessary.

**Algorithm (all computed at booking time; nothing stored, so nothing can drift)**
1. Compute `window` and `blocked` from the duration. Check it fits a bookable segment (D3).
2. Fetch **all** technicians free during `blocked` (not just the qualified ones).
3. **Windowed rarity:** for each tag, count its holders in that free set; weight = 1 / holders.
4. Keep technicians with the required skill. cost = sum of their tag weights. Sort ascending,
   tie-break by id.
5. Bays: those free and capable. Prefer general bays (NULL capability) when the service
   needs none.
6. Bind (insert). On `23P01`, the constraint name says whether the technician or the bay lost
   the race. Drop that one, take the next, retry (max 5). If none are left, return 409 with suggestions (D6).
   **Refined by D19:** steps 2–5 run in Go over free intervals, plus a reload-before-409 rule.

**Why the window pool:** booking a technician only consumes their capacity during this
window, so scarcity only matters among resources free in this window. Rarity over all staff
ignores bookings (e.g. the other EV tech is busy all day, so this one is effectively the last
EV tech for the slot). Known approximation: jobs that only partly overlap the window
see a slightly different free pool.

**This is a heuristic.** Selection is an online problem: future requests are unknown, so no
rule is optimal. The goal is to avoid wasting specialists, not to be optimal. The scoring
sits behind a small Go interface so another strategy (remaining-capacity rarity, load
balancing, batch optimisation) can replace it without touching the booking flow.

| Heuristic considered | Pool | Verdict |
|---|---|---|
| Skill count per technician | none | Rejected: treats all extra skills as equal |
| Rarity over all dealership staff | static | Rejected: blind to bookings, subtly wrong |
| **Rarity over free resources in window** | **window** | **Chosen** |
| Remaining skill-capacity for the day | day | Future |
| Demand forecasting / batch optimisation | future | Out of scope |

**How we got here**
1. AI proposed "least specialised first" by skill count.
2. Reviewer reframed selection as building candidate pairs and scoring them by tags. AI showed
   that the scores are separable, so pairs aren't needed.
3. AI proposed rarity weighting over all dealership staff and presented it as an improvement.
   **Reviewer caught that a static pool ignores who is actually free.**
4. AI retreated to skill count instead of fixing the pool. **This was a mistake: it sidestepped the issue.**
5. AI and reviewer talked past each other: "tag count" meant per-technician skills to the AI,
   but holders per tag to the reviewer. Reviewer flagged the miscommunication; AI restated
   both readings and confirmed.
6. Reviewer asked "windowed pool or whole-day pool?". The window pool follows from the fact
   that a booking only consumes capacity in its window.

Reviewer's stance: the goal is to show reasoned choices with the understanding we have,
not to claim the optimal implementation. Hence the strategy interface.

---

## D12: Skills and capability storage (agreed 2026-12-01; resolves P1)

**Decision:** Postgres **enum types**, with technicians holding a **list** of them.
```sql
CREATE TYPE skill          AS ENUM ('GENERAL', 'BRAKES', 'ALIGNMENT', 'EV_HV');
CREATE TYPE bay_capability AS ENUM ('ALIGNMENT_RIG', 'EV_SAFE');
technician.skills      skill[]              -- e.g. {GENERAL, EV_HV}
service_bay.capability bay_capability NULL  -- NULL = general bay (D11)
```
- The valid set is defined in the database, so typos are rejected on insert.
- Queries stay simple: `= ANY(skills)`, and `unnest(skills)` for windowed rarity (D11).
- Trade-off: adding a skill needs a migration (`ALTER TYPE ... ADD VALUE`). This is acceptable
  because skills change rarely.
- Implementation note: in Go they are string constants. In queries, cast `skills::text[]`
  (or register the enum array type with pgx).

| Option | Typo-safe | Simple queries | Per-skill details | Adding a skill |
|---|---|---|---|---|
| `text[]` | no | yes | no | free |
| **`enum[]`** | **yes** | **yes** | no | migration |
| Join tables (`skill`, `technician_skill`) | yes | no (joins) | yes | insert a row |

**Future:** move to join tables if skills need details such as certification expiry or level.

**How we got here:** AI proposed `text[]` with join tables as the alternative. Reviewer
identified that join tables are really about having a defined set of skills. AI offered
enum arrays as a middle ground that gives the defined set with array simplicity, and
the reviewer agreed.

---

## D13: Idempotency-Key is required (agreed 2026-12-01; supersedes part of D7)

**Decision:** `POST /api/v1/appointments` without `Idempotency-Key` returns
`400 IDEMPOTENCY_KEY_REQUIRED`.

**Why:** a booking has real-world effects, and retries are certain on mobile networks.
With one mandatory behaviour there is less to document and test, and clients have to
handle retries from the start. Strict first: relaxing a rule later is backwards-compatible,
tightening it is not.

**What optional would have meant:** correctness was already safe, because the vehicle-overlap
constraint (D8) blocks a duplicate retry. But the client would get a confusing
`409 VEHICLE_ALREADY_BOOKED` for its own booking.

**Cost:** curl and test calls must send a header. The demo script uses `uuidgen`.

**How we got here:** reviewer asked why the key was optional. AI admitted it had copied a
common default without deciding, and worked out what actually happens without a key.
Reviewer chose required: "simplicity first, loosen later".

---

## D14: API surface (agreed 2026-12-01, subject to reviewer's full code review; resolves P2)

Base path `/api/v1` (versioned from day one). Ops endpoints are unversioned.

| Method | Path | Purpose |
|---|---|---|
| POST | `/api/v1/appointments` | Book. `Idempotency-Key` **required** (D13). 201 + `Location` / 200 replay |
| GET | `/api/v1/appointments/{id}` | Fetch one booking |
| POST | `/api/v1/appointments/{id}/cancel` | Body `{cancelledBy: CUSTOMER\|DEALERSHIP, reason?}` (D15). Sets CANCELLED, which frees the slot. Cancelling again returns 200; 422 `APPOINTMENT_IN_PAST` |
| GET | `/api/v1/dealerships/{id}/availability?serviceTypeId=&date=` | Open **start ranges** for a dealership-local date (D19, supersedes 15-min step); same computation as booking |
| GET | `/api/v1/dealerships/{id}/appointments?date=[&status=]` | Advisor day view, sorted by start |
| GET | `/api/v1/dealerships` | Reference data: id, name, time zone |
| GET | `/api/v1/dealerships/{id}/service-types` | Services offered, with duration and requirements |
| GET | `/api/v1/customers/{id}/vehicles` | Customer's vehicles |
| GET | `/healthz`, `/readyz`, `/metrics`, `/docs`, `/demo` | Liveness, readiness (DB), Prometheus, Swagger UI, demo client |

**Responses**
- An appointment includes the service type, the chosen technician and bay, and its window in UTC
  and dealership-local time plus the zone name (D5). The blocked window (with buffer) is internal
  and not exposed.
- Availability returns open times only, not which technician or bay. Assignment happens at booking time.
  Slots are hints, not holds (D1, D6).

**Errors:** `{error, message, details}` with specific codes. `400` INVALID_REQUEST /
IDEMPOTENCY_KEY_REQUIRED; `404` NOT_FOUND; `409` NO_AVAILABILITY (+ suggestions) /
VEHICLE_ALREADY_BOOKED; `422` OUTSIDE_BOOKABLE_HOURS / LEAD_TIME_VIOLATION / BEYOND_HORIZON /
VEHICLE_NOT_OWNED / SERVICE_NOT_OFFERED / IDEMPOTENCY_KEY_REUSED / APPOINTMENT_IN_PAST;
`503` UNAVAILABLE (DB down, or race retries exhausted, which is transient and unlike NO_AVAILABILITY).

**Cross-cutting:** UUID IDs; `X-Request-ID` echoed or generated.

**Out of scope:** reschedule (cancel + book), admin CRUD (seed data covers it), pagination, authentication.

**How we got here:** AI's first draft had only booking + fetch + reference data, sized to the
brief's three requirements. Reviewer said the API was too thin and asked not to cut scope
artificially. AI proposed availability, cancel and the advisor day view (all reusing existing
logic). Reviewer accepted them. Reviewer also questioned the optional idempotency key (D13).
Final approval is deferred until the reviewer has read the implementation in full.

---

## D15: Observability (agreed 2026-12-01; resolves P3)

**Goal:** answer "is booking working, and if not, why?" and "where do we need capacity?"
without a debugger.

**Logs** (`slog` JSON to stdout): one access line per request (request_id, method, route,
status, duration); one booking-outcome line (request_id, dealership, service type, result,
reason, retries, chosen technician and bay); warnings for conflict retries. **IDs only, no
personal data.**

**Metrics** (Prometheus `/metrics`)
| Metric | Purpose |
|---|---|
| `http_requests_total{route,status}`, `http_request_duration_seconds{route}` | Traffic, errors, latency |
| `booking_requests_total{dealership, result, reason}` | `result` = success / rejected / failed. **Success rate** (business) vs **system-failure rate** (alerting) are kept separate, so outages are not hidden behind normal "no slot" answers |
| `booking_cancellations_total{dealership, cancelled_by}` | Customer vs dealership cancellations |
| `booking_conflict_retries_total{resource}` | How often the D1 race actually happens |
| `booking_candidates{resource}` histogram | Free qualified technicians and bays per request: how close to capacity |
| pgx pool stats | DB connection saturation |

Labels are limited to bounded sets (dealership, result, reason, resource). Customer and
appointment IDs never become labels; they stay in logs only.

**Tracing:** OpenTelemetry spans for request → validate → find candidates → score → insert
attempts, carrying the request_id. Exported to stdout by default, OTLP via env var.

**Health:** `/healthz` (liveness), `/readyz` (DB ping).

**Cancel attribution (API change to D14):** the cancel body is `{cancelledBy: CUSTOMER|DEALERSHIP,
reason?}`. New appointment columns: `cancelled_by`, `cancelled_at`, `cancel_reason`.
Dealership-initiated cancellations suggest operational problems; customer-initiated ones suggest
no-shows or reminder problems.

**Capacity dashboard (shipped):** Prometheus + Grafana in Docker Compose with a
pre-provisioned dashboard:
- **Utilisation leaderboard:** booked ÷ bookable minutes per dealership, from Grafana's
  **Postgres data source** (a read replica in production), joined with no-availability
  rate, sorted descending. Reading it: high utilisation + high no-availability means add
  capacity; high + low means efficiently full; low + high means a skill or bay mismatch.
- Success rate vs system-failure rate; cancellations by `cancelled_by`; conflict retries;
  latency.

**Not built (design doc only):** alert rules and SLOs (e.g. system-failure rate > 1%,
p99 booking < 300ms).

**Rejected:** a leaderboard API endpoint plus a `booking_attempt` table. It is an
operations concern, not a customer feature: customers already see open slots through
availability.

**How we got here:** AI proposed technical defaults (RED metrics, conflict retries,
candidate counts). **Reviewer added the business signals:** a capacity leaderboard across
dealerships, cancellation attribution (customer vs dealership) and success rate, to track
system failure. AI split "full" into utilisation and unmet demand, and separated rejected
from failed. AI proposed the leaderboard as an API endpoint. **Reviewer pushed back:**
it's redundant for customers, who see availability when booking. That made it
dashboard-only, which also removed the need for a `booking_attempt` table. Reviewer
proposed fictional dealership names and addresses and chose to ship the dashboard.

---

## D16: Test strategy, races first (agreed 2026-12-01; resolves P4)

**Principle:** races are the core of this problem. Single-request rules are easy to get
right; the hard part is keeping them right when requests collide. So race tests get the most effort.

**Unit (pure `schedule` package, no DB)**
- Overlap: the 8 relative positions + buffer boundary (12:10 accepted, 12:05 rejected) (D2).
- Segment fit: lunch break, wind-down, closed days, whole-appointment-must-fit (D3).
- Time zones: DST date, non-UTC dealership, local weekday ≠ UTC weekday (D5).
- Windowed rarity scoring and tie-break (D11). Suggestion search (D6).

**Integration (testcontainers Postgres)**
- Happy path; every D8/D14 error code; exclusion constraints for tech, bay and vehicle.
- Idempotent replay; same key with a different body → 422; missing key → 400 (D13).
- 409 with suggestions; EV tech kept free for an EV job (D11).
- **Cancel frees the slot** (book → cancel → rebook succeeds); cancel attribution stored (D15).
- **Availability agrees with booking:** every slot returned can be booked, and a slot that
  can't be booked is not returned (same rules, D14).

**Race suite**
Harness:
- start barrier (all goroutines released at once)
- **pgx pool size ≥ goroutine count** (otherwise the pool serialises requests and the test proves nothing)
- **reusable invariant checker:** a SQL self-join asserting that no overlapping
  non-cancelled appointments exist per tech, bay and vehicle. It checks DB state, not
  just responses, and runs after every test.
- `go test -race -count=20`: race bugs are probabilistic.

| # | Race | Expected |
|---|---|---|
| R1 | 50 requests, same slot, 1 tech + 1 bay | exactly 1 created, 49 NO_AVAILABILITY, 1 row |
| R2 | 50 requests, same slot, 3 techs + 3 bays | exactly 3 created, distinct techs and bays |
| R3 | partially overlapping starts, one tech | only non-overlapping succeed |
| R4 | buffer-boundary race (12:05 vs 12:10 after a 12:00 end) | 12:05 never coexists |
| R5 | techs plentiful, 1 bay | retry drops only the bay (constraint name); exactly 1 succeeds |
| R6 | same Idempotency-Key × 20 concurrently | 1 row; all responses carry the same appointment ID |
| R7 | same vehicle, overlapping times | at most one succeeds |
| R8 | cancel vs book on the same slot | invariant holds; rebooking succeeds only after the cancel commits |
| R9 | forced > 5 consecutive conflicts | 503 UNAVAILABLE, no partial rows |
| R10 | raw SQL overlapping inserts (bypassing the app) | rejected by Postgres: the guarantee lives in the DB |
| R11 | randomised stress (hundreds of random book/cancel calls in parallel) | invariant holds; only expected response codes |

**How we got here:** AI drafted a must-have list with one concurrency test. Reviewer
identified races as the core of the problem and asked to test them hard. AI expanded it into a
race suite with a harness that guards against false passes (pool-size trap, barrier,
DB-state invariant, repeated runs).

---

## D17: Code layout, configuration, seed data (accepted 2026-12-01; resolves P5–P7)

Accepted as drafted, provisionally: the reviewer will revisit these while reading the code.

### Code layout (was P5)
```
cmd/server/          main, wiring
internal/http/       handlers, errors, middleware (request ID, logging, metrics)
internal/booking/    validate → select → bind; Scorer interface
internal/schedule/   pure logic: intervals, segments, tz (no DB)
internal/store/      pgx repositories, SQL
migrations/          goose .sql (schema + seed)
api/openapi.yaml
web/demo/index.html
deploy/              prometheus.yml, grafana provisioning (D15)
```

### Configuration (was P6)
Env: `DATABASE_URL`, `PORT`, `LOG_LEVEL`, `OTEL_EXPORTER`. Per-dealership settings (buffer,
lead time) live in the DB. Suggestion step, count and horizon are env vars with defaults.
Docker Compose runs app + Postgres + Prometheus + Grafana.

### Seed data (was P7)
Fictional dealerships (fictional names and addresses, real vehicle makes), each with a story for the demo and dashboard:

| Dealership | City (fictional) | Zone | Story |
|---|---|---|---|
| Harbourside Motors | Port Maren | Europe/London | Constantly full: high utilisation + high no-availability, so "add capacity" |
| Northgate Auto Centre | Port Maren | Europe/London | Healthy: busy, rarely turns customers away |
| Kestrel Lane Service | Port Maren | Europe/London | Skill mismatch: low utilisation, EV requests rejected (no EV tech) |
| Lotus Bay Motors | Lotus Bay | Asia/Ho_Chi_Minh | Time zone case + high dealership-initiated cancellations |

Bookable hours with a lunch break. Technicians with mixed skills (at most one EV tech per site). Bays:
general + alignment. Service types: oil change, brake service, alignment, EV battery check.
Customers with vehicles. **Seeded history** (past appointments and cancellations) so the
dashboard shows meaningful numbers on first run.

---

## D18: Scalability, performance, reliability (agreed 2026-12-01; resolves P8)

**Rules live in one place (pure Go), the DB guarantees correctness**
- Booking, availability and suggestions all work the same way: **load** the dealership's
  technicians, bays, segments and the relevant days' appointments (1 query or a few), then
  **compute** free + qualified + score in the pure `schedule` package, then (booking only) **insert**.
- The rule exists once, so availability and booking cannot drift. It is unit-testable without a DB.
- Races are still handled by the exclusion constraints + retry (D1, D11). The Go logic does not
  need to be race-free: if two requests both think a technician is free, the DB rejects one.
- Rejected: one SQL query per candidate slot. That is ~40 queries per availability call and
  hundreds per 7-day suggestion search.
- Kept: the "availability agrees with booking" test (D16) as a guard.

**Scalability**
- The app is stateless (locks live in the DB), so it scales horizontally behind a load balancer.
- Contention is per technician or bay, never global. More dealerships does not mean more lock contention.
- DB scale path (design doc): read replicas (availability, day view, Grafana) → **hash/list
  partition appointments by dealership**, which keeps exclusion constraints valid on PG 17+ if
  `dealership_id WITH =` is included → shard by dealership group (consistent hashing) if one
  cluster is outgrown.
- **Not** partitioned by time: a range key can't be compared with `=` in an overlap constraint, so
  the DB guarantee would be lost. Old history is archived to a history table instead.
- **A hot dealership is a business capacity signal (dashboard, D15), not a database problem:**
  a full shop is still only hundreds of bookings a day.

**Performance (built)**
- The GiST indexes from the exclusion constraints, plus a B-tree on `(dealership_id, lower(appointment_window))`
  for day loads.
- Target (design doc): p99 booking < 300 ms at dealership scale.

**Reliability (built)**
- HTTP server timeouts plus a per-request context deadline passed to every DB call.
- Graceful shutdown on SIGTERM (stop accepting, finish in-flight requests, close the pool).
- DB down: `/readyz` fails and requests get 503, not hangs.
- Internal conflict retry (max 5, D11). Safe client retries through the required idempotency key (D13).
- Migrations run at startup (goose). In production they would be a separate job (design doc).
- Design doc only: Postgres HA/failover, backups and point-in-time recovery, gateway rate limiting.

**How we got here:** AI drafted the scale/performance/reliability split. Reviewer
recalled the "ring" (consistent hashing) and asked about partitioning out busy dealerships,
then rejected that themselves: a busy dealership should add capacity based on the
dashboard. AI agreed (busy shop ≠ busy DB) and pointed out that partitioning by time
breaks exclusion constraints. AI proposed availability computed in memory. Reviewer asked
what that meant, and the explanation exposed that the two options duplicated the rule;
AI then proposed one Go implementation shared by booking and availability. Reviewer reacted
to the ~40 queries per call of the per-slot approach.

---

## D19: Availability via free intervals, no time grid (agreed 2026-12-01; supersedes parts of D6, D14, refines D11, D18)

**Idea:** free time is the complement of booked time. Load once, build free intervals in
memory, decide, book immediately. No stepping through candidate start times.

**Data structure:** per resource (technician or bay), a sorted list of intervals.
All of this is pure Go in the `schedule` package and unit-tested.
```
free(R)       = segments − blocked windows of R          (interval subtraction)
starts(R, S)  = for each free gap g:  [g.start, latestStart(g)]
                latestStart(g) = min(g.end − (d + b),  segmentEnd(g) − d)
                (the buffer may run past the segment end, D3)
techStarts    = ∪ starts(R) over technicians qualified for S   (interval union)
bayStarts     = ∪ starts(R) over bays capable for S
availability  = techStarts ∩ bayStarts                          (interval intersection)
```
- **Availability** returns these **start ranges** (earliest and latest start, inclusive, in UTC +
  local). The client may display them as buttons on any grid it likes; the grid is display only.
- **Booking at t:** t must lie inside `availability`. Then, among the resources whose own
  `starts` contain t, score with windowed rarity (D11) and pick.
- **Suggestions (D6):** the earliest start of each of the next ranges after the requested time,
  max 3, within the 7-day horizon.
- **Times have minute precision** (seconds must be 0).
- Booking and availability are literally the same computation, so they cannot drift.

**Query budget per booking**
| Case | Queries |
|---|---|
| No collision | 1 load + 1 insert = **2** |
| Each collision | +1 insert (next candidate, **no reload**) |
| Candidates exhausted | +1 reload, once, before answering 409 |
| Cap | 5 insert attempts in total, then 503 UNAVAILABLE |
Compared with the rejected per-slot approach: ~30–40 queries per call, or hundreds for a 7-day suggestion search.

**Retry policy and why it's safe**
- On a collision the constraint name says what was lost (technician or bay). Drop it and try the next
  candidate from the data already loaded.
- Stale data can be **too optimistic** (shows someone free who was just booked). The constraint
  catches that, and the worst case is another collision.
- Stale data can be **too pessimistic** (misses a cancellation). So reload once before answering "no availability".

**Rejected alternatives**
- One SQL query per 15-minute slot: too many round trips.
- Bitsets on a 15-minute grid: exact only if all times and durations align to the grid, which would
  force rounding durations.

**How we got here (the AI anchored on its own earlier choice)**
1. AI had carried the 15-minute step from D6 into every later design and kept optimising
   around it: per-slot queries ("~40 queries"), then the bitset/grid-alignment question.
2. Reviewer asked why the count was 30–40, and then why we check at fixed steps at all.
3. **Reviewer derived the approach from first principles:** fetch the booked intervals once;
   no bookings means the whole segment is free; build the intervals in memory; decide; book
   immediately, with no feedback loop to the user, so collisions only cost retries (with a max).
4. AI formalised it (interval subtract/union/intersect, segment-end buffer edge case) and
   noted that collisions don't require a reload, except once before declaring no availability.
5. Reviewer confirmed that the worst case is bounded and far below the per-slot approach.

Lesson for the narrative: the AI optimised *within* an assumption it had introduced itself;
the reviewer removed the assumption.

---

## Open items (to decide)
- [x] Bay capabilities: see D4.
- [x] Time zones: see D5.
- [x] Tie-break rule: least specialised first, see D4.
- [x] Idempotency: see D7.
- [x] Validation: see D8.
- [x] Unavailable slot: see D6.

---

# PROPOSED: pending review (not yet agreed)

AI-drafted defaults for the remaining engineering decisions. Each section is reviewed
separately and then moved up as an agreed decision (D12+). **Nothing here is built
until it has been reviewed.**

## P1: Skills storage. Agreed, see D12.

## P2: API. Agreed, see D14.

## P3: Observability. Agreed, see D15.

## P4: Must-have tests. Agreed, see D16.

## P5–P7. Accepted, see D17.

## P8: Scalability, performance, reliability. Agreed, see D18.

---

# Build log

## Slice 1: repo, Postgres, schema + seed (2026-12-01)

**Built:** `docker-compose.yml` (Postgres 17 on host port 55432), `migrations/00001_schema.sql`,
`migrations/00002_seed.sql`, `scripts/verify_constraints.sql`, `Makefile`. goose runs as a Go tool dependency.

**Verified:** `make db-reset verify-db` gives 16/16 constraint checks passing. Rejections: tech/bay/vehicle
overlap, B-covers-A, 12:05 buffer violation, duplicate idempotency key, malformed windows, cross-dealership
tech, unowned vehicle, enum typo, overlapping segments, half-set cancellation. Acceptances: 12:10
buffer boundary, vehicle back-to-back at 12:00, rebooking a cancelled slot.

**Schema details added beyond D1–D19 (for reviewer to check)**
- **Composite foreign keys** enforce D8 relationships in the DB: tech/bay belong to the appointment's
  dealership, the vehicle belongs to the customer, the dealership offers the service. Skill qualification
  stays in app logic (an array-containment check can't be a foreign key).
- **CHECKs on window shape:** `[)` bounds, non-empty, blocked window starts with and covers the appointment window.
- **Cancellation consistency:** status, cancelled_at and cancelled_by are all set together.
- **No overlapping bookable segments** per dealership and weekday (custom `timerange` + exclusion).
- `idempotency_key` is `NOT NULL UNIQUE` (D13). Seed rows use `seed-...` keys.
- **Seed: 4 bays per dealership** (2 general, alignment, EV-safe), not the 3 in D17. An EV service
  needs an EV-safe bay, and the history generator pairs technician M with bay M.

**Seed result (past 28 days)**
| Dealership | Utilisation | Cancellations |
|---|---|---|
| Harbourside | 0.63 | 23 customer |
| Northgate | 0.51 | 15 customer |
| Lotus Bay | 0.40 | 38 **dealership** |
| Kestrel Lane | 0.23 | 5 customer |
The ranking and the cancellation story come out as designed. Harbourside's "constantly full" shows as
0.63, not ~0.95: history jobs are packed back-to-back per segment, and long jobs leave unusable gaps
(e.g. one 2h EV job in a 3.5h morning). A "full" shop is still below 1.0 utilisation. Its
no-availability rate will come from runtime demo traffic (Prometheus).

**AI mistakes caught in this slice (both by the AI during verification)**
1. The seed's idempotency keys would have collided: the slot counter restarts per segment, so two segments
   on one day produced identical keys. Spotted on re-read before running; fixed by including the segment start.
2. The verification script's "expect accept" helper recorded its result *inside* the subtransaction it
   then rolled back, so accepted cases silently vanished from the report. Spotted because the report
   had 13 rows instead of 16; fixed by recording outside the sub-block. Lesson: a test harness that
   can lose results can report false confidence. Check the count, not just the PASS lines.

## Slices 2–6: logic, service, API, observability, demo client (2026-12-01)

**Built**
- `internal/schedule`: pure rules (interval algebra, segments + time zones, start ranges, windowed rarity).
- `internal/booking`: service (validate → load → decide → bind/retry), `Store` port, domain errors.
- `internal/store`: pgx + hand-written SQL, batched state load.
- `internal/http`: all D14 endpoints, request IDs, access log, error mapping.
- `internal/observability`: Prometheus metrics, OTel tracing, slog with request_id/trace_id.
- `cmd/server`: env config, migrations on start, graceful shutdown.
- `api/openapi.yaml` (+ Swagger UI at `/docs`).
- `Dockerfile` and compose with app + Postgres + Prometheus + Grafana, plus a provisioned dashboard.
- `scripts/demo.sh` and `web/demo/index.html` (demo client, D10).

**Verification**
- Unit tests (`internal/schedule`): the 8 overlap positions, buffer boundary, segment fit, DST and
  local-weekday cases, interval algebra, windowed rarity. A property test checks that the interval
  algebra (availability) and the direct rule (booking) agree at every minute across 300 random calendars.
  **Mutation check:** dropping the buffer, or using a naive overlap test, fails 3 and 5 tests respectively.
- Integration (testcontainers Postgres): booking flow, validation codes, specialist protection, suggestions,
  cancel, availability-agrees-with-booking (probes every 5 min of a day), Lotus Bay time zone, HTTP layer.
- Race suite R1–R11: **`go test -race -count=20` passes 20/20**, invariant checker clean every run.
- Running stack: `scripts/demo.sh` against the real server gives the expected codes for every scenario,
  1×201 + 19×409 on a 20-way EV race, and structured logs carry request_id. Both Grafana datasources
  are healthy and the dashboard loads with 12 panels.

### Deviations from agreed decisions (for reviewer to confirm)

1. **D1 amended: per-resource advisory locks in the insert transaction.** *Needs your decision.*
   The race suite found that concurrent overlapping inserts **deadlock** (`40P01`): an exclusion
   constraint writes its index entry first and checks after, so two in-flight inserts can each wait
   on the other's uncommitted entry. Postgres resolves that only after `deadlock_timeout` (1s), which
   cascaded to 47s requests under a 50-way race. The invariant always held; only latency and errors
   were affected. Fix: inside the insert transaction, take `pg_advisory_xact_lock` on the technician,
   bay and vehicle **in sorted key order**, so conflicting inserts queue and fail fast with `23P01`.
   Locks are per resource (unrelated bookings never wait) and released at commit. **The exclusion
   constraint is still the guarantee; the locks only order the work.** `40P01` is also kept as a
   retryable backstop (`ErrTransientConflict`). The R5 test asserts it never fires. Suite time went from 82s to 4s.
   This touches your earlier concern that "locking in Postgres is heavy": these are transaction-scoped
   locks held for milliseconds on 3 keys, not table locks.
2. **D19 query budget is not literally "1 load + 1 insert".** Validation does a few small lookups
   (dealership, customer, vehicle, service type + offered), then the state is **one batched round trip**
   (pgx batch: segments, technicians, bays, busy), then the insert transaction, then a fetch of the created
   row. That's about 7 queries in 4–5 round trips, fixed and independent of the day length. The comparison
   with per-slot querying still holds. Reference lookups could be cached later.
3. **D15 tracing default is `none`, not `stdout`.** stdout spans would drown the JSON logs. Set
   `OTEL_EXPORTER=stdout` or `otlp` to enable.
4. **Metric series are pre-initialised at zero** for known dealerships and all bounded result/reason pairs.
   Found while verifying the dashboard: a Prometheus counter series is born on its first increment
   already holding its value, so `increase()` reported a 0 no-availability rate on a fresh system.
5. **Dealership metric label is `unknown`** until the service has confirmed the dealership exists, so
   random IDs can't create unbounded series.
6. **API shape details** (D14 left them open): the appointment returns a `vehicle` object (not just
   `vehicleId`). Instants in error details are `{utc, local}` pairs. Availability returns
   `{earliestStart, latestStart}` (inclusive) per range. The time fields in errors carry `timezone`.
7. **The idempotency lookup runs before validation**, so a retry gets its original booking even if,
   for example, the lead time has since passed (D7 intent).
8. **Cancelling twice keeps the first attribution** (the second call is a no-op returning the record).
9. **Testing on Colima:** testcontainers needs `DOCKER_HOST` from the docker context, plus a socket override.
   The Makefile derives both automatically.

### Observations worth discussing (not changed)
- **Deterministic tie-break piles concurrent requests onto the same technician.** In R5 (5 equal
  technicians, 1 bay, 50 requests) every loser first collided on the same tech, then on the bay
  (49 + 49 retries). Correct, but wasteful under contention. A randomised tie-break among equal-cost
  candidates would spread load. Kept deterministic for predictable tests and demo. Candidate for future work.
- **Windowed rarity produces genuine ties.** With one BRAKES tech and one EV tech left free, both are
  "the last of their skill" and score equally. Working as designed (see the AI mistake below).

### Not verified (browser extension was not connected)
- That Grafana's **cross-datasource join** (Postgres utilisation + Prometheus no-availability rate in one
  leaderboard table) renders as one merged table. Both halves return correct data via the Grafana API.
  If the join doesn't render, the fallback is two side-by-side panels.
- Clicking through the **demo client**. Its page is served, its JS parses, and the time-display helper
  was unit-checked, but the UI flow has not been exercised in a browser.

### AI mistakes caught in these slices
1. **Specialist test expectation was wrong, not the code.** I expected the third oil change to avoid the
   EV tech. With one BRAKES tech left as well, both are equally scarce, so it's a legitimate tie.
   The test now asserts only what the heuristic promises.
2. **R7 used start times that don't overlap** (09:30–10:15 and 10:15–11:00 only touch), so two bookings
   for the same car were legitimately allowed. A single run passed. **The `-count=20` repetition caught
   it**, which shows why D16 insisted on repeated runs.
3. **The HTTP test server wasn't wired like production** (pool metrics not registered). Fixed to mirror `cmd/server`.
4. **Dashboard showed 0% no-availability** (counter-birth problem above). Caught by querying Prometheus
   directly instead of trusting that the panel "loaded".
5. **Demo background traffic reused one vehicle**, so it mostly produced `VEHICLE_ALREADY_BOOKED` instead of
   exercising capacity. It now rotates through 16 seeded vehicles.

## Code review changes (2026-12-02, user reviewing)
1. **Trace spans were named after the raw path, including IDs** (user challenged the no-framework choice;
   the AI found the bug while defending it). A custom otelhttp span-name formatter used `r.URL.Path`, so
   every `/appointments/{id}` call got its own span name. That defeats grouping in a tracing backend.
   - **The AI's first fix was wrong.** It renamed the span inside each handler. The new test failed: otelhttp
     v0.72 already renames spans to the route pattern after routing, so our rename was overwritten.
     It was our custom formatter that broke a correct default.
   - **Real fix: delete the formatter.** We also dropped a fragile type assertion that carried the route to
     logs and metrics; `accessLog` now reads `r.Pattern`, which `ServeMux` sets when it routes.
   - New test `TestHTTP_SpanAndRouteUsePattern`.
   - **Lesson on the stdlib choice:** the bug was in hand-written glue, not in `net/http`. The user's
     point stands, that maintained middleware carries verification we don't have.
2. **The booking request was parsed twice** (user, reading `toDomain`: "why don't you use json mapping?").
   `bookRequestJSON` declared the IDs and `start` as `string`, then `toDomain` re-parsed them by hand with
   `uuid.Parse` / `time.Parse`. It looped over a Go map, so with two bad IDs the error named a random one.
   - **Fix (user's pattern): decode into typed fields, then validate.** The fields are now `uuid.UUID` and
     `time.Time`, so `encoding/json` does the parsing (RFC 3339 requires an offset, as before). `toDomain`
     keeps only the checks a decoder can't do (required fields; missing ones decode to zero values).
   - Cost: format errors use the library's wording (e.g. "invalid UUID length: 3") instead of naming the field.
   - New test case "missing field"; the existing bad-UUID and no-offset cases still pass.
   - Supersedes part of the D9 note "rejected a validation library": the hand-written parsing was the
     wrong place to save a dependency.

### Still to do (deliverables)
README (build/run/test + AI Collaboration Narrative), System Design Document (diagram + assembled from
this log), video. Baseline committed as 1e4354c.
