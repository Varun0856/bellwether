# Everyday commands. Run `make help`.
BIN := bin/bellwether
PG_URL := postgres://postgres:bw@localhost:5433/bellwether?sslmode=disable

.PHONY: help build test selftest demo db db-stop

help: ## list commands
	@grep -E '^[a-z-]+:.*##' $(MAKEFILE_LIST) | sed 's/:.*##/\t/'

build: ## compile to bin/bellwether
	go build -o $(BIN) ./cmd/bellwether

test: ## unit tests (race detector on)
	go test -race ./...

selftest: build ## start the real gateway and check everything works
	$(BIN) selftest

demo: build ## demo with a browser dashboard (uses the database from `make db`)
	BELLWETHER_DATABASE_URL='$(PG_URL)' $(BIN) demo

db: ## start a throwaway Postgres in Docker on :5433
	docker run -d --name bellwether-pg -e POSTGRES_PASSWORD=bw -e POSTGRES_DB=bellwether -p 5433:5432 postgres:16

db-stop: ## remove that Postgres (its data is deleted)
	docker rm -f bellwether-pg
