DATABASE_URL ?= postgres://scheduler:scheduler@localhost:55432/scheduler?sslmode=disable

# Testcontainers needs the Docker socket. Docker Desktop works out of the box; for Colima and
# similar, take the host from the active docker context and tell Ryuk where the socket is
# inside the VM.
DOCKER_HOST ?= $(shell docker context inspect --format '{{.Endpoints.docker.Host}}' 2>/dev/null)
TEST_ENV = DOCKER_HOST=$(DOCKER_HOST) $(if $(findstring colima,$(DOCKER_HOST)),TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock)

.PHONY: help up down reset logs demo test test-unit test-race verify-db db-up migrate run fmt vet

help:         ## list targets
	@grep -E '^[a-z-]+:.*##' $(MAKEFILE_LIST) | sed 's/:.*##/ ·/'

up:           ## build and start app + Postgres + Prometheus + Grafana
	docker compose up -d --build --wait

down:         ## stop everything (keeps data)
	docker compose down

reset:        ## wipe the database volume and start fresh (re-seeds relative to today)
	docker compose down -v
	$(MAKE) up

logs:         ## follow the app's JSON logs
	docker compose logs -f app

demo:         ## run the curl walkthrough + background traffic (needs `make up`)
	./scripts/demo.sh

test:         ## all tests: unit + integration (real Postgres via testcontainers) with the race detector
	$(TEST_ENV) go test -race ./...

test-unit:    ## pure unit tests only (no Docker)
	go test -short ./...

test-race:    ## race suite R1-R11, 20 times (D16)
	$(TEST_ENV) go test -race -count=20 -run Race ./internal/integration/

verify-db:    ## SQL constraint sanity checks against the compose database
	docker compose exec -T postgres psql -U scheduler -d scheduler -q < scripts/verify_constraints.sql

db-up:        ## start only Postgres (for running the server locally)
	docker compose up -d --wait postgres

migrate:      ## apply migrations to the compose database with the goose CLI
	go tool goose -dir migrations postgres "$(DATABASE_URL)" up

run: db-up    ## run the server locally against the compose database
	go run ./cmd/server

fmt:          ## format
	gofmt -w cmd internal migrations api web

vet:          ## vet
	go vet ./...
