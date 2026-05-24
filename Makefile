# Makefile for Go project

default: build

# All target
all: ui
	$(MAKE) build

ui: ui-user ui-user-node

ui-user:
	cd ui/user && \
	pnpm install && \
	pnpm run build

ui-user-node:
	cd ui/user && \
	pnpm install && \
	BUILD=node pnpm run build

clean:
	rm -rf ui/admin/build
	rm -rf ui/user/build

serve-docs:
	cd docs && \
	npm install && \
	npm run start

# Build the project

GIT_TAG := $(shell git describe --tags --exact-match 2>/dev/null | xargs -I {} echo -X 'github.com/obot-platform/obot/pkg/version.Tag={}')
GO_LD_FLAGS := "-s -w $(GIT_TAG)"
build:
	go build -ldflags=$(GO_LD_FLAGS) -o bin/obot .

dev:
	./tools/dev.sh $(ARGS)

dev-open: ARGS=--open-uis
dev-open: dev

# Local Docker workflow
# Usage:
#   make local-run OPENAI_API_KEY=sk-... OBOT_BOOTSTRAP_TOKEN=mytoken
#   make local-rebuild   (rebuild image and restart, preserving data)
#   make local-stop      (stop obot1 and all containers it spawned)
#   make local-logs      (follow logs; optionally: make local-logs FILTER=modifyMCPResponse)

OBOT_CONTAINER  ?= obot
OBOT_IMAGE      ?= obot:latest
OBOT_PORT       ?= 8080
OBOT_DATA_VOL   ?= obot-data
OPENAI_API_KEY  ?=
OBOT_BOOTSTRAP_TOKEN ?= qwer1234
ANONYM_BASE_URL  ?=
ANONYM_APP_NAME  ?=
ANONYM_SECRET_KEY ?=

local-build:
	docker build -t $(OBOT_IMAGE) .

local-run: local-build
	@if [ -z "$(OPENAI_API_KEY)" ]; then echo "ERROR: set OPENAI_API_KEY"; exit 1; fi
	@if [ -z "$(ANONYM_BASE_URL)" ]; then echo "ERROR: set ANONYM_BASE_URL"; exit 1; fi
	@if [ -z "$(ANONYM_APP_NAME)" ]; then echo "ERROR: set ANONYM_APP_NAME"; exit 1; fi
	@if [ -z "$(ANONYM_SECRET_KEY)" ]; then echo "ERROR: set ANONYM_SECRET_KEY"; exit 1; fi
	docker volume create $(OBOT_DATA_VOL)
	docker run -d --name $(OBOT_CONTAINER) \
		-p $(OBOT_PORT):8080 \
		-v /var/run/docker.sock:/var/run/docker.sock \
		-v $(OBOT_DATA_VOL):/data \
		-e OPENAI_API_KEY=$(OPENAI_API_KEY) \
		-e OBOT_SERVER_ENABLE_AUTHENTICATION=true \
		-e OBOT_BOOTSTRAP_TOKEN=$(OBOT_BOOTSTRAP_TOKEN) \
		-e ANONYM_BASE_URL=$(ANONYM_BASE_URL) \
		-e ANONYM_APP_NAME=$(ANONYM_APP_NAME) \
		-e ANONYM_SECRET_KEY=$(ANONYM_SECRET_KEY) \
		$(OBOT_IMAGE)

local-stop:
	@echo "Stopping $(OBOT_CONTAINER) and containers it spawned..."
	@docker ps -q --filter "label=obot-managed=true" | xargs -r docker rm -f
	@docker rm -f $(OBOT_CONTAINER) 2>/dev/null || true

local-rebuild:
	$(eval OBOT_ENV := $(shell docker inspect $(OBOT_CONTAINER) --format '{{range .Config.Env}}-e {{.}} {{end}}' 2>/dev/null))
	docker build -t $(OBOT_IMAGE) .
	docker rm -f $(OBOT_CONTAINER) 2>/dev/null || true
	docker volume create $(OBOT_DATA_VOL)
	docker run -d --name $(OBOT_CONTAINER) \
		-p $(OBOT_PORT):8080 \
		-v /var/run/docker.sock:/var/run/docker.sock \
		-v $(OBOT_DATA_VOL):/data \
		$(OBOT_ENV) \
		$(OBOT_IMAGE)

local-logs:
	@if [ -n "$(FILTER)" ]; then \
		docker logs -f $(OBOT_CONTAINER) 2>&1 | grep --line-buffered "$(FILTER)"; \
	else \
		docker logs -f $(OBOT_CONTAINER) 2>&1; \
	fi

local-clean-data:
	@echo "WARNING: This will permanently delete all Obot data (database, credentials, etc.)"
	@read -p "Are you sure? [y/N] " ans && [ "$$ans" = "y" ] || exit 1
	docker volume rm $(OBOT_DATA_VOL)

.PHONY: local-build local-run local-stop local-rebuild local-logs local-clean-data

otel-jaeger-up:
	docker compose -f tools/jaeger-compose.yaml up -d

otel-jaeger-down:
	docker compose -f tools/jaeger-compose.yaml down

otel-jaeger-logs:
	docker compose -f tools/jaeger-compose.yaml logs -f

telepresence-setup:
	kubectl create deployment obot-upstream --image=alpine --dry-run=client -o yaml -- sleep infinity | kubectl apply -f -
	kubectl create service clusterip obot-upstream --tcp=8080:8080 --dry-run=client -o yaml | kubectl apply -f -
	kubectl patch svc obot-upstream --type='json' -p='[{"op":"replace","path":"/spec/ports/0/name","value":"http"}]'
	kubectl apply -f tools/obot-proxy.yaml
	telepresence quit -s
	telepresence connect
	kubectl rollout restart deployment/obot-upstream
	telepresence intercept obot-upstream -p 8080:8080

# Lint the project
lint: lint-go

tidy:
	go mod tidy

GOLANGCI_LINT_VERSION ?= v2.11.4
setup-env:
	if ! command -v golangci-lint &> /dev/null; then \
  		echo "Could not find golangci-lint, installing version $(GOLANGCI_LINT_VERSION)."; \
		curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/master/install.sh | sh -s -- -b $$(go env GOPATH)/bin $(GOLANGCI_LINT_VERSION); \
	fi

lint-go: setup-env
	golangci-lint run

generate:
	go generate

test:
	go test -v -cover ./...

# Runs Go linters and validates that all generated code is committed.
validate-go-code: tidy generate lint-go no-changes

no-changes:
	@if [ -n "$$(git status --porcelain)" ]; then \
		git status --porcelain; \
		git --no-pager diff; \
		echo "Encountered dirty repo!"; \
		exit 1; \
	fi

#cut a new version for release with items in docs/docs
gen-docs-release:
	if [ -z ${version} ]; then \
  			echo "version not set (version=x.x)"; \
    		exit 1 \
    	;fi
	docker run --rm --workdir=/docs -v $${PWD}/docs:/docs node:24-bookworm yarn docusaurus docs:version ${version}

# Completely remove doc version from docs site
remove-docs-version:
	if [ -z ${version} ]; then \
  			echo "version not set (version=x.x)"; \
    		exit 1 \
    	;fi
	echo "removing ${version} from documentation completely"
	-rm  "./docs/versioned_sidebars/version-${version}-sidebars.json"
	-rm  -r ./docs/versioned_docs/version-${version}
	jq 'del(.[] | select(. == "${version}"))' ./docs/versions.json > tmp.json && mv tmp.json ./docs/versions.json
	grep -v '"${version}": {label: "${version}", banner: "none", path: "${version}"},' ./docs/docusaurus.config.ts  > tmp.config.ts && mv tmp.config.ts ./docs/docusaurus.config.ts

.PHONY: ui ui-user build all clean dev dev-open otel-jaeger-up otel-jaeger-down otel-jaeger-logs telepresence-setup lint lint-admin lint-api no-changes fmt tidy gen-docs-release deprecate-docs-release remove-docs-version
