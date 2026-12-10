# One target for each check CI runs; CONTRIBUTING.md says what each needs. `make help` lists them.
.PHONY: help image up build lint test-short test test-budget console docs contract proto

BACKEND := application/backend

help: ## List the targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-12s %s\n", $$1, $$2}'

image: ## Build the one image from this checkout, tagged fiatless
	docker build --target omnibus --file application/deploy/Dockerfile --tag fiatless .

up: ## Run the demo stack: testnet only, fixed demo credentials, on this machine only
	docker compose -f application/deploy/local/compose.yml up --build

build: ## Build and vet the backend
	cd $(BACKEND) && go build ./... && go vet ./...

lint: ## gofmt and golangci-lint over the backend, as CI's lint job runs them (CI pins golangci-lint 2.15.0)
	cd $(BACKEND) && test -z "$$(gofmt -l .)" && golangci-lint run ./...

test-short: ## The backend tests that need neither Docker nor PostgreSQL
	cd $(BACKEND) && go test -short -count=1 ./...

test: ## The whole backend suite, longest packages first; needs Docker
	cd $(BACKEND) && go test -p 8 -count=1 $$(../../.github/ci/test-shard.sh 0 1)

test-budget: ## The wall-clock budget tests, alone and one at a time, on a quiet host
	.github/ci/budget-tests.sh

console: ## The console: install, lint, type-check, test and bundle
	cd application/frontend/admin-app && npm ci && npm run lint && npm run typecheck && npm test && npm run bundle

docs: ## The docs site: install, test, check that the generated pages are current, build
	cd application/frontend/docs-site && npm ci && npm test && python3 -m unittest && npm run gen && \
	    git diff --exit-code -- . && test -z "$$(git status --porcelain --untracked-files=all -- .)" && npm run build

contract: ## The release contract, and proof that each of its checks can fail
	scripts/release/verify-production-contract.sh && scripts/release/verify-production-contract.sh --self-test

proto: ## Regenerate the Tron protos from the proto/tron submodule
	cd $(BACKEND) && ./gen-proto.sh
