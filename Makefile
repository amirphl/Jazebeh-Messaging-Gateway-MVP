.PHONY: generate check-contract test verify build integration
# Python tooling is development-only; Docker runtime uses the embedded contract.
generate:
	python3 scripts/generate_routes.py
	python3 scripts/generate_models.py
check-contract:
	python3 scripts/generate_routes.py --check
	python3 scripts/generate_models.py --check
	python3 scripts/check_contract.py
test:
	go test ./...
integration:
	@test -n "$$TEST_DATABASE_URL" || (echo 'Set TEST_DATABASE_URL to a disposable empty DB'; exit 1)
	go test -run TestPostgres -count=1 -v ./...
verify: check-contract
	go vet ./...
	go test -race ./...
	go build ./...
build:
	docker compose build
# Optional full SDK generation; Go application uses contract-derived route manifest + explicit DTOs.
.PHONY: sdk
sdk:
	mkdir -p api
	go run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.8.0 -config scripts/oapi-codegen.yaml openapi-mvp.yaml

.PHONY: offline-test
offline-test:
	GO111MODULE=off GOTOOLCHAIN=local go test -race -v core.go config.go models_gen.go candoo.go status_logic.go core_test.go candoo_test.go
