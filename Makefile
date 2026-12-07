ARCH ?= amd64
DEPLOY_DIR ?= dist/portable

.PHONY: build build-web build-linux build-windows build-all deploy-linux deploy-windows run run-api run-web seed-examples test-unit test-integration test-coverage test-perf test-e2e lint lint-max-file check

build-web:
	npm --prefix web run build

build: build-web
	go build -o bin/phototracker ./cmd/phototracker

build-linux: build-web
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) go build -o bin/phototracker-linux-$(ARCH) ./cmd/phototracker

build-windows: build-web
	CGO_ENABLED=0 GOOS=windows GOARCH=$(ARCH) go build -o bin/phototracker-windows-$(ARCH).exe ./cmd/phototracker

build-all: build-linux build-windows

deploy-linux: build-linux
	ARCH=$(ARCH) ./scripts/deploy-linux.sh "$(DEPLOY_DIR)"

deploy-windows: build-windows
	@if command -v pwsh >/dev/null 2>&1; then \
		pwsh -NoProfile -NonInteractive -File scripts/deploy-windows.ps1 -DeployDir "$(DEPLOY_DIR)" -Arch "$(ARCH)" < /dev/null; \
	elif command -v powershell.exe >/dev/null 2>&1 && command -v wslpath >/dev/null 2>&1; then \
		mkdir -p "$(DEPLOY_DIR)"; \
		win_script="$$(wslpath -w "$(CURDIR)/scripts/deploy-windows.ps1")"; \
		win_dir="$$(wslpath -w "$(DEPLOY_DIR)")"; \
		powershell.exe -NoProfile -NonInteractive -InputFormat None -ExecutionPolicy Bypass -File "$$win_script" -DeployDir "$$win_dir" -Arch "$(ARCH)" < /dev/null; \
	else \
		echo "Run on Windows PowerShell: scripts\\deploy-windows.ps1 -DeployDir <DIR> -Arch $(ARCH)" >&2; \
		exit 1; \
	fi

run:
	@trap 'trap - INT TERM EXIT; kill $$(jobs -p) 2>/dev/null' INT TERM EXIT; \
	go run ./cmd/phototracker & \
	npm --prefix web run dev & \
	wait

run-api:
	go run ./cmd/phototracker

run-web:
	npm --prefix web run dev

seed-examples:
	mkdir -p photos
	cp -rn examples/photos/. photos/

test-unit:
	go test -short -race ./cmd/... ./internal/...
	npm --prefix web run test:unit

test-integration:
	go test -race -run Integration ./cmd/... ./internal/...

test-coverage:
	go test -race -coverpkg=./internal/... -coverprofile=coverage.out -covermode=atomic ./internal/...
	./scripts/check-coverage.sh coverage.out
	npm --prefix web run test:coverage

test-perf: build
	go test -v -run='^TestPerf' ./internal/...
	go test -bench=. -benchmem -run=^$$ ./internal/...
	@if [ -f e2e/package.json ] && node -e "const p=require('./e2e/package.json'); process.exit(p.scripts && p.scripts['test:perf'] ? 0 : 1)"; then \
		E2E_BINARY="$(CURDIR)/bin/phototracker" npm --prefix e2e run test:perf; \
	else \
		echo "Skipping E2E perf benchmarks (e2e/ scheduled for Phase 5/6)."; \
	fi

test-e2e: build
	@if [ -f e2e/package.json ]; then \
		E2E_BINARY="$(CURDIR)/bin/phototracker" npm --prefix e2e test; \
	else \
		echo "Skipping E2E tests (e2e/ scheduled for Phase 5)."; \
	fi

lint-max-file:
	./scripts/lint-max-file.sh

lint:
	golangci-lint run
	@diff_out="$$(golangci-lint fmt --diff)" || exit 1; \
	if [ -n "$$diff_out" ]; then \
		printf '%s\n' "$$diff_out"; \
		echo "FAIL: gofumpt formatting differences found. Run 'golangci-lint fmt'." >&2; \
		exit 1; \
	fi
	npm --prefix web run lint
	npm --prefix web run typecheck
	@if [ -f e2e/package.json ]; then \
		npm --prefix e2e run typecheck; \
	fi

check: lint-max-file lint test-coverage test-e2e test-perf
