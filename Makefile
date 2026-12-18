DATABASE_URL ?= postgres://app:app@localhost:5432/installments?sslmode=disable

.PHONY: run test test-db up down logs demo lint

run:            ## run the API with the in-memory store
	go run ./cmd/api

test:           ## unit, HTTP and webhook tests (no database needed)
	go test -race ./...

test-db:        ## also run the store tests against Postgres (make up first)
	DATABASE_URL=$(DATABASE_URL) go test -race -count=1 ./...

up:             ## start Postgres, the API and the demo merchant
	docker compose up --build -d

down:
	docker compose down -v

logs:           ## follow the API and merchant logs
	docker compose logs -f api merchant

demo:           ## create an order, pay it off, and show the webhooks the merchant got
	./scripts/demo.sh

lint:
	test -z "$$(gofmt -l .)" && go vet ./...
