TEST_DATABASE_URL ?= postgres://synapse:synapse@localhost:55432/synapse?sslmode=disable
TEST_S3_ENDPOINT ?= localhost:59000
COMPOSE ?= podman compose

.PHONY: up down run test test-integration lint

up:                ## start Postgres and RustFS
	$(COMPOSE) -f deploy/compose.yaml up -d

down:              ## stop them (data volumes are kept)
	$(COMPOSE) -f deploy/compose.yaml down

run:               ## run the API (reads .env)
	go run ./cmd/synapse serve

test:              ## unit tests
	go test ./...

test-integration:  ## unit + integration tests against the compose services
	SYNAPSE_TEST_DATABASE_URL="$(TEST_DATABASE_URL)" \
	SYNAPSE_TEST_S3_ENDPOINT="$(TEST_S3_ENDPOINT)" SYNAPSE_TEST_S3_ACCESS_KEY=synapse SYNAPSE_TEST_S3_SECRET_KEY=synapse-secret \
	go test -tags integration ./...

lint:
	go vet ./...
	gofmt -l .
