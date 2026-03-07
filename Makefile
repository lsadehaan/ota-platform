.PHONY: build test lint run-manager run-sender run-smsc migrate docker-up docker-down

build:
	go build -o bin/ota-manager ./cmd/ota-manager
	go build -o bin/sms-sender ./cmd/sms-sender
	go build -o bin/mock-smsc ./cmd/mock-smsc

test:
	go test ./... -v -count=1

lint:
	golangci-lint run ./...

run-manager:
	go run ./cmd/ota-manager

run-sender:
	go run ./cmd/sms-sender

run-smsc:
	go run ./cmd/mock-smsc

migrate-up:
	migrate -path db/migrations -database "$$DATABASE_URL" up

migrate-down:
	migrate -path db/migrations -database "$$DATABASE_URL" down

docker-up:
	docker-compose -f deployments/docker-compose.yml up -d

docker-down:
	docker-compose -f deployments/docker-compose.yml down

web-dev:
	cd web && npm run dev

web-build:
	cd web && npm run build
