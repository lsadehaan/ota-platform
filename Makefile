.PHONY: build test lint e2e-test run-engine run-smsc run-db-migrate migrate-up migrate-down engine-up engine-down engine-up-load web-dev web-build

build:
	go build -o bin/ota-engine ./cmd/ota-engine
	go build -o bin/db-migrate ./cmd/db-migrate

test:
	go test ./... -v -count=1

lint:
	golangci-lint run ./...

E2E_TEST_TIMEOUT ?= 30m
e2e-test:
	go test -tags=e2e ./e2e -v -count=1 -timeout=$(E2E_TEST_TIMEOUT)

run-engine:
	go run ./cmd/ota-engine

run-db-migrate:
	go run ./cmd/db-migrate

# The mock SMSC is go-smsc's, at the commit the compose file pins.
run-smsc:
	go run github.com/idnteq/go-smsc/cmd/mock-smsc@$(shell sed -n 's/.*go-smsc\.git\#//p' deployments/docker-compose.engine.yml) -response-after-delivery=false

# The schema has Go steps (card keys are encrypted with the key store master
# key), so only cmd/db-migrate applies it.
migrate-up:
	go run ./cmd/db-migrate

migrate-down:
	migrate -path db/migrations -database "$$DATABASE_URL" down

engine-up:
	docker compose -f deployments/docker-compose.engine.yml up -d

engine-down:
	docker compose -f deployments/docker-compose.engine.yml down

engine-up-load:
	docker compose -f deployments/docker-compose.engine.yml -f deployments/docker-compose.engine-load.yml up -d

web-dev:
	cd web && npm run dev

web-build:
	cd web && npm run build
