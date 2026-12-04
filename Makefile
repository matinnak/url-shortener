TEST_DATABASE_URL ?= postgres://postgres:postgres@localhost:5432/url_shortener_test?sslmode=disable
TEST_REDIS_URL    ?= redis://localhost:6379/1

.PHONY: tidy run build test test-integration vet up down

tidy:            ## download dependencies and update go.sum
	go mod tidy

run:             ## run the server locally (needs PostgreSQL and Redis)
	go run ./cmd/server

build:
	CGO_ENABLED=0 go build -trimpath -o bin/url-shortener ./cmd/server

test:            ## unit + HTTP tests (no external services needed)
	go test -race ./...

test-integration: ## tests against real PostgreSQL and Redis
	TEST_DATABASE_URL="$(TEST_DATABASE_URL)" TEST_REDIS_URL="$(TEST_REDIS_URL)" \
		go test -race -tags integration ./...

vet:
	go vet ./...
	go vet -tags integration ./...

up:              ## start PostgreSQL, Redis and the app with Docker Compose
	docker compose up --build

down:
	docker compose down
