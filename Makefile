# Hanzo Cloud (OSS) — light host + per-app ZAP plugin fleet (HIP-0106).
#
# Local cluster & coding lifecycle follows the canonical Hanzo CLI §6 contract:
#   make local               -> hanzo up --local (fast local OCI build + load; APP=<name> rebuilds one app)
#   make up / down           -> hanzo up / hanzo down
#   make start / stop        -> start / stop this repo's Cloud workload (keeps shared runtime warm)
#   make start-vm / stop-vm  -> hanzo start / hanzo stop  (checkpoints & resumes runtime disk)
#   make reset-vm            -> hanzo reset (discards saved runtime disk checkpoint)
#   make doctor              -> hanzo doctor --offline
#   make smoke               -> smoke probe against SMOKE_BASE_URL (default: http://127.0.0.1:36930)
#   make dev / debug         -> hanzo dev / hanzo dev --debug
#   make logs                -> project-scoped Cloud workload logs
#   make clean               -> remove build artifacts only

.DEFAULT_GOAL := help

GO              ?= go
export GOWORK   := off

DOCKER_IMAGE    ?= ghcr.io/hanzoai/cloud
DOCKER_TAG      ?= main

# Prefer a `hanzo` binary that supports `up --local` when HANZO is not explicitly set:
# checks PATH first, then ~/.local/bin and sibling/standard hanzoai/cli builds.
ifeq ($(origin HANZO),undefined)
HANZO := $(shell \
  for c in "$$(command -v hanzo 2>/dev/null)" \
           "$(HOME)/.local/bin/hanzo" \
           "$(CURDIR)/../cli/target/release/hanzo" \
           "$(CURDIR)/../cli-local/target/release/hanzo" \
           "$(HOME)/work/hanzo/cli/target/release/hanzo" \
           "$(HOME)/work/hanzoai/cli/target/release/hanzo"; do \
    [ -n "$$c" ] && [ -x "$$c" ] && "$$c" up --help 2>/dev/null | grep -q -e '--local' && { printf '%s' "$$c"; exit 0; }; \
  done; \
  printf 'hanzo')
endif
HANZO ?= hanzo
HANZO_CLOUD_IMAGE ?= ghcr.io/hanzoai/cloud:main

LDFLAGS         ?= -s -w
DEBUG           ?= 0
ifeq ($(DEBUG),1)
override LDFLAGS :=
DEBUG_GCFLAGS = -gcflags="all=-N -l"
else
DEBUG_GCFLAGS =
endif

VERSION         ?= $(shell git describe --tags --always --dirty 2>/dev/null)
REVISION        ?= $(shell git describe --always --abbrev=40 --match='' --dirty 2>/dev/null)
STAMP            = -X hanzo.ai/cloud/sdk/env.version=$(VERSION) -X hanzo.ai/cloud/sdk/env.revision=$(REVISION)

CGO_ENABLED     ?= 0
TAGS            := $(if $(filter 1,$(CGO_ENABLED)),libsqlite3 sqlite_fts5 sqlite_math_functions,sqlite_fts5 sqlite_math_functions)
ifeq ($(CGO_ENABLED),1)
export CGO_CFLAGS  := -DSQLITE_HAS_CODEC -DSQLITE_USE_URI=1 -I/usr/include/sqlcipher
export CGO_LDFLAGS := -lsqlcipher
endif
TEST_TAGS       := sqlite_fts5 sqlite_math_functions

DEV_KMS_KEY     := AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=
DEV_CSRF_KEY    := ZGV2LWNzcmYta2V5LWZvci10ZXN0cy1vbmx5LTAwMDA=
TEST_ENV         = CLOUD_KMS_MASTER_KEY_REF="$${CLOUD_KMS_MASTER_KEY_REF:-$(DEV_KMS_KEY)}" CONSOLE_CSRF_KEY="$${CONSOLE_CSRF_KEY:-$(DEV_CSRF_KEY)}"

APPS            := $(shell sed -n '/Coresident: *true/d; s/.*{Name: "\([^"]*\)".*/\1/p' manifest/apps.go)
COMPOSE_DIR     ?= .compose
COMPOSE_JOBS    ?= 8
LOGS_WAIT       ?= 15s

include mk/fleet.mk

.PHONY: help build cloud fleet ship apps plugin generate hanzo vm-host vm-host-install env up down start stop start-vm stop-vm down-vm reset-vm restart status local local-image doctor dev debug boot dev-stop smoke logs zipdoc-check closure closure-check test test-fast vet lint tidy docker docker-push compose hooks clean

help: ## Show available targets.
	@awk 'BEGIN{FS=":.*##";printf "\nUsage: make <target>\n\nTargets:\n"} /^[a-zA-Z0-9_-]+:.*##/{printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

# ── Build targets ──────────────────────────────────────────────────────────────

build: cloud ## Build the light host into ./bin/cloud (default fast path).

cloud: ## Build the light host into ./bin/cloud.
	@mkdir -p bin
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build $(DEBUG_GCFLAGS) -tags "$(TAGS)" -ldflags="$(LDFLAGS) $(STAMP)" -o bin/$@ ./cmd/$@
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o bin/confine ./cmd/confine
	@echo ">> bin/cloud — $$(CGO_ENABLED=$(CGO_ENABLED) $(GO) list -deps ./cmd/cloud | wc -l) packages, $$(du -h bin/cloud | cut -f1)"

PLUGIN_BUILD = CGO_ENABLED=$(CGO_ENABLED) $(GO) build $(if $(filter 1,$(DEBUG)),,-trimpath) $(DEBUG_GCFLAGS) -tags "$(TAGS)" -ldflags="$(LDFLAGS)" -o bin/

FLEET           ?= core

fleet: ## Build slim multi-call plugin pack (FLEET=core|full) + symlinks into ./bin.
	@mkdir -p bin
	CGO_ENABLED=$(CGO_ENABLED) $(GO) run ./cmd/fleet -group core -tags "$(TAGS)" -ldflags="$(LDFLAGS)" -o bin/core -links bin
	@if [ "$(FLEET)" = "full" ]; then \
	  CGO_ENABLED=$(CGO_ENABLED) $(GO) run ./cmd/fleet -group ext -tags "$(TAGS)" -ldflags="$(LDFLAGS)" -o bin/ext -links bin; \
	fi

apps: ## Build every OSS app plugin binary into ./bin.
	@mkdir -p bin
	$(PLUGIN_BUILD) $(addprefix ./plugin/,$(APPS))
	@echo ">> apps: $(words $(APPS)) binaries in ./bin ($$(du -sh bin | cut -f1))"

ship: cloud apps ## Build the full release layout into ./bin (host + all OSS plugins).
	@echo ">> ship: cloud + $(words $(APPS)) per-app plugins in ./bin ($$(du -sh bin | cut -f1))"

plugin: ## Build ONE app plugin into ./bin: make plugin APP=iam.
	@test -n "$(APP)" || { echo "usage: make plugin APP=<name>"; echo "apps: $(APPS)"; exit 1; }
	@echo "$(APPS)" | tr ' ' '\n' | grep -qx "$(APP)" || { echo "no app named $(APP) in manifest/apps.go"; exit 1; }
	@mkdir -p bin
	$(PLUGIN_BUILD) ./plugin/$(APP)

generate: ## Scaffold missing plugin/<app>/main.go and validate manifest bijection.
	$(GO) run ./plugin/gen-app-cmds

hanzo: ## Build the client-only control CLI into ./bin/hanzo.
	@mkdir -p bin
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build -ldflags="$(LDFLAGS) -X main.version=$(VERSION)" -o bin/$@ ./cmd/$@

# ── Canonical §6 Local Lifecycle & Fast Inner-Loop DX Targets ──────────────────

vm-host: ## Check what hanzo-vm needs from this host (KVM; cloud-hypervisor on Linux x86-64).
	@./scripts/vm-host.sh check

vm-host-install: ## Install the pinned, checksum-verified cloud-hypervisor into ~/.local/bin.
	@./scripts/vm-host.sh install

env: ## Fetch local-dev OAuth secrets from Hanzo KMS (local-dev/*) into .env (mode 0600, values never printed).
	@set -eu; \
	  umask 077; \
	  tmp=".env.tmp.$$$$"; \
	  err=".env.err.$$$$"; \
	  trap 'rm -f "$$tmp" "$$err"' EXIT; \
	  : > "$$tmp"; \
	  fetched=0; \
	  echo "→ Hanzo KMS: org hanzo, path local-dev/*, env dev then prod"; \
	  echo "  cli: $(HANZO) ($$($(HANZO) --version 2>/dev/null || echo 'version unknown'))"; \
	  for key in GITHUB_CLIENT_ID GITHUB_CLIENT_SECRET GITHUB_APP_ID GOOGLE_CLIENT_ID GOOGLE_CLIENT_SECRET; do \
	    val=""; src=""; why=""; \
	    for kenv in dev prod; do \
	      if raw=$$($(HANZO) --as hanzo kms secrets get "local-dev/$$key" --env "$$kenv" 2>"$$err"); then \
	        val=$$(printf '%s' "$$raw" | python3 -c 'import json,sys; d=json.load(sys.stdin); print((d.get("value") or (d.get("secret") or {}).get("value") or (d.get("data") or {}).get("value") or "").strip())' 2>/dev/null || true); \
	        if [ -n "$$val" ]; then src="$$kenv"; break; fi; \
	        why="$$why$$kenv: answer carried no value; "; \
	      else \
	        reason=$$(python3 -c 'import json,re,sys; s=sys.stdin.read().strip(); m=re.search(r"-> (\d+): (\{.*\})", s); print((m.group(1) + " " + (json.loads(m.group(2)).get("detail") or "")).strip() if m else (s.splitlines() or ["no output"])[0])' < "$$err" 2>/dev/null || head -n1 "$$err"); \
	        why="$$why$$kenv: $$reason; "; \
	      fi; \
	    done; \
	    if [ -n "$$val" ]; then \
	      printf '%s=%s\n' "$$key" "$$val" >> "$$tmp"; \
	      fetched=$$((fetched + 1)); \
	      printf '  ✓ %-22s loaded (env %s)\n' "$$key" "$$src"; \
	    else \
	      printf '  ○ %-22s skipped — %s\n' "$$key" "$${why%; }"; \
	    fi; \
	  done; \
	  if [ "$$fetched" -eq 0 ]; then \
	    echo "✗ no key loaded; .env left unchanged"; \
	    echo "  sign in with 'hanzo auth login'; list what exists with '$(HANZO) --as hanzo kms secrets list'"; \
	    exit 1; \
	  fi; \
	  chmod 600 "$$tmp"; \
	  mv "$$tmp" .env; \
	  echo "✓ wrote .env (mode 0600, $$fetched key(s) loaded)"

up: ## Bring up local Hanzo Cloud stack (preserves local checkout image after `make local`, else HANZO_CLOUD_IMAGE).
	@set -eu; \
	  if [ -f .env ]; then set -a; . ./.env; set +a; fi; \
	  if [ "$(origin HANZO_CLOUD_IMAGE)" = "file" ] && [ -f "$(LOCAL_IMAGE)/index.json" ]; then \
	    APP="$(APP)" $(HANZO) up --local --no-ui; \
	  else \
	    $(HANZO) up --cloud "$(HANZO_CLOUD_IMAGE)"; \
	  fi

down: ## Tear down local workloads while keeping the shared k3s runtime warm (hanzo down).
	@$(HANZO) down

start-vm: vm-host ## Start the local Hanzo microVM + k3s runtime without deploying workloads (hanzo start).
	@$(HANZO) start

stop-vm: ## Gracefully checkpoint and shut down the local Hanzo microVM + k3s runtime (hanzo stop).
	@$(HANZO) stop

down-vm: stop-vm ## Alias for stop-vm.

reset-vm: ## Stop the local Hanzo runtime and discard its saved state checkpoint (keeps base image).
	@$(HANZO) reset

start: vm-host ## Start this repo's Cloud workload on the local runtime (defaults to ghcr.io/hanzoai/cloud:main).
	@set -eu; \
	  img="$(HANZO_CLOUD_IMAGE)"; \
	  case "$$img" in \
	    oci.hanzo.ai/hanzoai/*|oci.hanzo.ai/hanzo-inc/*|ghcr.io/hanzoai/*|ghcr.io/hanzo-inc/*) ;; \
	    *) echo "Expected a Hanzo-owned image (got $$img)" >&2; exit 1 ;; \
	  esac; \
	  if [ -f .env ]; then set -a; . ./.env; set +a; fi; \
	  echo "Starting local Hanzo Cloud workload with $$img"; \
	  exec $(HANZO) up --no-ui --cloud "$$img"

stop: ## Stop this repo's Cloud workload without killing the shared k3s runtime or sibling services.
	@if [ -f "$(HOME)/.kube/hanzo.yaml" ]; then \
	  KUBECONFIG="$(HOME)/.kube/hanzo.yaml" $(HANZO) k8s delete deployment/cloud service/cloud -n hanzo --ignore-not-found >/dev/null 2>&1 || $(HANZO) down; \
	else \
	  $(HANZO) down; \
	fi

restart: ## Restart this repo's Cloud workload on the shared runtime.
	@$(MAKE) --no-print-directory stop
	@$(MAKE) --no-print-directory start

status: ## Inspect local cluster and workload status.
	@$(HANZO) up status

dev: ## Launch Hanzo Dev coding session in this repository (hanzo dev).
	@$(HANZO) dev

debug: ## Launch Hanzo Dev coding session with debug logging enabled (hanzo dev --debug).
	@$(HANZO) dev --debug

# Fast local OCI build & containerd load (`make local` / `make local APP=<name>`).
LOCAL_ARCH          ?= $(shell $(GO) env GOHOSTARCH)
LOCAL_DIR           := bin/local
LOCAL_BIN           := $(LOCAL_DIR)/linux-$(LOCAL_ARCH)
LOCAL_IMAGE         := $(LOCAL_DIR)/image
LOCAL_RUNTIME       := $(LOCAL_DIR)/runtime-$(LOCAL_ARCH).oci.tar
LOCAL_RUNTIME_STAMP := $(LOCAL_DIR)/.runtime-$(LOCAL_ARCH).stamp
LOCAL_TREE_STAMP    := $(LOCAL_DIR)/.tree-$(LOCAL_ARCH).stamp
LOCAL_PACK          := $(LOCAL_DIR)/pack
LOCAL_NAME          ?= hanzo.local/hanzoai/cloud
LOCAL_ALPINE_BASE   ?= docker.io/library/alpine:3.22@sha256:14358309a308569c32bdc37e2e0e9694be33a9d99e68afb0f5ff33cc1f695dce
LOCAL_VERSION       ?= v0.0.0-local.g$(shell git rev-parse --short=12 HEAD 2>/dev/null)$(shell git diff --quiet HEAD 2>/dev/null || echo .dirty)
LOCAL_GO             = GOOS=linux GOARCH=$(LOCAL_ARCH) CGO_ENABLED=0 $(GO) build -trimpath -buildvcs=false -tags "$(TAGS)"

# Keyed by the content hash of ONLY the runtime rootfs stages in Dockerfile, so
# branch switches or edits to Go build stages never trigger a network rebuild.
$(LOCAL_RUNTIME_STAMP): Dockerfile
	@mkdir -p $(LOCAL_DIR)
	@set -eu; \
	  want="$$( { printf '%s\n' "$(LOCAL_ALPINE_BASE)"; awk '/^FROM .* AS rootfs$$/{p=1} p{print} /^COPY --link --from=shimmed/{exit}' Dockerfile; } | openssl dgst -sha256 | awk '{print $$NF}')-$(LOCAL_ARCH)"; \
	  if [ "$$want" != "$$(cat $@ 2>/dev/null || true)" ] || [ ! -s "$(LOCAL_RUNTIME)" ]; then \
	    echo ">> the runtime image (the Dockerfile's runtime target, once per runtime rootfs)"; \
	    rm -f $(LOCAL_RUNTIME).tmp; \
	    $(HANZO) build --target runtime --platform linux/$(LOCAL_ARCH) --build-arg ALPINE_BASE="$(LOCAL_ALPINE_BASE)" --memory 2048 --disk-size 8192 -o $(LOCAL_RUNTIME).tmp . || { rm -f $(LOCAL_RUNTIME).tmp; exit 1; }; \
	    mv $(LOCAL_RUNTIME).tmp $(LOCAL_RUNTIME); \
	  fi; \
	  printf '%s\n' "$$want" > $@

$(LOCAL_RUNTIME): $(LOCAL_RUNTIME_STAMP)
	@test -s $@ || { rm -f $(LOCAL_RUNTIME_STAMP); $(MAKE) --no-print-directory $(LOCAL_RUNTIME_STAMP); }

$(LOCAL_PACK): cmd/pack/main.go cmd/pack/layout.go go.mod
	@mkdir -p $(LOCAL_DIR)
	@CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o $@ ./cmd/pack

local-image: $(LOCAL_RUNTIME) $(LOCAL_PACK) ## Build THIS checkout as a zstd OCI image layout in bin/local/image (APP=<name> rebuilds one app after initial build).
	@mkdir -p $(LOCAL_BIN)
	@set -eu; \
	  if [ -n "$(APP)" ] && [ -f "$(LOCAL_BIN)/.fleet" ]; then \
	    echo "$(APPS)" | tr ' ' '\n' | grep -qx "$(APP)" || { echo "no app named $(APP) — check 'make plugin'" >&2; exit 1; }; \
	    rm -f $(LOCAL_TREE_STAMP); \
	    echo ">> fast local build: cloud + $(APP)"; \
	    $(LOCAL_GO) -ldflags="$(LDFLAGS) -X hanzo.ai/cloud/sdk/env.version=$(LOCAL_VERSION) -X hanzo.ai/cloud/sdk/env.revision=$(REVISION)" -o $(LOCAL_BIN)/cloud ./cmd/cloud; \
	    $(LOCAL_GO) -ldflags="$(LDFLAGS)" -o $(LOCAL_BIN)/ ./cmd/confine; \
	    rm -f "$(LOCAL_BIN)/$(APP)"; \
	    $(LOCAL_GO) -ldflags="$(LDFLAGS)" -o $(LOCAL_BIN)/ ./plugin/$(APP); \
	    ref="$$($(LOCAL_PACK) -base $(LOCAL_RUNTIME) -bin $(LOCAL_BIN) -out $(LOCAL_IMAGE) -name $(LOCAL_NAME) -version $(LOCAL_VERSION) -revision $(REVISION))"; \
	    printf '%s\n' "$$ref" > $(LOCAL_IMAGE)/.ref; \
	    printf '%s\n' "$$ref"; \
	    exit 0; \
	  fi; \
	  sig="$$( { \
	    git rev-parse HEAD 2>/dev/null || echo no-git; \
	    printf 'ver=%s rev=%s tags=%s ld=%s fleet=%s\n' "$(LOCAL_VERSION)" "$(REVISION)" "$(TAGS)" "$(LDFLAGS)" "$(FLEET)"; \
	    openssl dgst -sha256 $(LOCAL_PACK) $(LOCAL_RUNTIME_STAMP) 2>/dev/null || true; \
	    git diff HEAD --binary 2>/dev/null | openssl dgst -sha256; \
	    git ls-files --others --exclude-standard 2>/dev/null | LC_ALL=C sort | while IFS= read -r f; do [ -f "$$f" ] && openssl dgst -sha256 "$$f"; done; \
	  } | openssl dgst -sha256 | awk '{print $$NF}' )"; \
	  if [ -z "$(APP)" ] && [ "$$sig" = "$$(cat $(LOCAL_TREE_STAMP) 2>/dev/null || true)" ] && [ -f "$(LOCAL_BIN)/.fleet" ] && [ -f "$(LOCAL_IMAGE)/index.json" ]; then \
	    cat $(LOCAL_IMAGE)/.ref 2>/dev/null || true; \
	    exit 0; \
	  fi; \
	  rm -rf "$(LOCAL_BIN)" && mkdir -p "$(LOCAL_BIN)"; \
	  $(LOCAL_GO) -ldflags="$(LDFLAGS) -X hanzo.ai/cloud/sdk/env.version=$(LOCAL_VERSION) -X hanzo.ai/cloud/sdk/env.revision=$(REVISION)" -o $(LOCAL_BIN)/cloud ./cmd/cloud; \
	  $(LOCAL_GO) -ldflags="$(LDFLAGS)" -o $(LOCAL_BIN)/ ./cmd/kmsfetch ./cmd/confine ./plugin/smoke; \
	  $(GO) run ./cmd/fleet -group core -goos linux -goarch "$(LOCAL_ARCH)" -cgo 0 -tags "$(TAGS)" -ldflags="$(LDFLAGS)" -o "$(LOCAL_BIN)/core" -links "$(LOCAL_BIN)"; \
	  if [ "$(FLEET)" = "full" ]; then \
	    $(GO) run ./cmd/fleet -group ext -goos linux -goarch "$(LOCAL_ARCH)" -cgo 0 -tags "$(TAGS)" -ldflags="$(LDFLAGS)" -o "$(LOCAL_BIN)/ext" -links "$(LOCAL_BIN)"; \
	  fi; \
	  if [ -s internal/pin/plugins.lock ]; then cp internal/pin/plugins.lock "$(LOCAL_BIN)/plugins.lock"; fi; \
	  touch $(LOCAL_BIN)/.fleet; \
	  ref="$$($(LOCAL_PACK) -base $(LOCAL_RUNTIME) -bin $(LOCAL_BIN) -out $(LOCAL_IMAGE) -name $(LOCAL_NAME) -version $(LOCAL_VERSION) -revision $(REVISION))"; \
	  printf '%s\n' "$$ref" > $(LOCAL_IMAGE)/.ref; \
	  printf '%s\n' "$$sig" > $(LOCAL_TREE_STAMP); \
	  printf '%s\n' "$$ref"

local: ## Build THIS checkout and run it in the local runtime (hanzo up --local; APP=<name> fast single-app rebuild).
	@$(HANZO) up --help 2>/dev/null | grep -q -e '--local' || { \
	  echo "$(HANZO) has no \`up --local\`: it is older than the release that loads a local image." >&2; \
	  echo "Upgrade it (hanzo upgrade), or point HANZO at a build of hanzoai/cli that has it." >&2; exit 1; }
	@set -eu; if [ -f .env ]; then set -a; . ./.env; set +a; fi; APP="$(APP)" FLEET="$(FLEET)" $(HANZO) up --local --no-ui

doctor: ## Inspect what the local runtime was given, what Cloud was told, and whether they agree (hanzo doctor).
	@$(HANZO) doctor --offline

BOOT_APPS       ?= base kms iam o11y audit
BOOT_LISTEN     ?= 127.0.0.1:8080
BOOT_ZAP_LISTEN ?= 127.0.0.1:9653

boot: cloud ## Build and boot a local loopback OSS Cloud host + core plugins (BOOT_APPS=...).
	@set -eu; \
	  mkdir -p bin .dev/data; \
	  if [ -f .dev/cloud.pid ] && kill -0 "$$(cat .dev/cloud.pid)" 2>/dev/null; then \
	    echo "Local Cloud already running (pid $$(cat .dev/cloud.pid)) on http://$(BOOT_LISTEN)"; \
	    exit 0; \
	  fi; \
	  if [ ! -f .dev/master.key ]; then \
	    (umask 077 && openssl rand -base64 32 > .dev/master.key); \
	  fi; \
	  if [ -f .env ]; then set -a; . ./.env; set +a; fi; \
	  CGO_ENABLED=$(CGO_ENABLED) $(GO) run ./cmd/fleet -apps "$(BOOT_APPS)" -tags "$(TAGS)" -ldflags="$(LDFLAGS)" -o bin/core -links bin; \
	  CLOUD_LISTEN="$(BOOT_LISTEN)" \
	  CLOUD_ZAP_LISTEN="$(BOOT_ZAP_LISTEN)" \
	  CLOUD_DATA_DIR=".dev/data" \
	  CLOUD_KMS_MASTER_KEY_REF="$$(cat .dev/master.key)" \
	  CONSOLE_CSRF_KEY="$${CONSOLE_CSRF_KEY:-$(DEV_CSRF_KEY)}" \
	  ./bin/cloud >.dev/cloud.log 2>&1 & \
	  pid=$$!; echo "$$pid" > .dev/cloud.pid; \
	  for i in $$(seq 1 40); do \
	    if curl -fsS "http://$(BOOT_LISTEN)/healthz" >/dev/null 2>&1; then \
	      echo "Hanzo Cloud (OSS) ready on http://$(BOOT_LISTEN) (pid $$pid, logs: .dev/cloud.log)"; \
	      exit 0; \
	    fi; \
	    if ! kill -0 "$$pid" 2>/dev/null; then \
	      echo "Cloud failed to start; tail of .dev/cloud.log:" >&2; \
	      tail -n 20 .dev/cloud.log >&2; \
	      rm -f .dev/cloud.pid; \
	      exit 1; \
	    fi; \
	    sleep 0.25; \
	  done; \
	  echo "Timed out waiting for http://$(BOOT_LISTEN)/healthz (check .dev/cloud.log)" >&2; \
	  exit 1

dev-stop: ## Stop a local loopback instance started with `make boot`.
	@set -eu; \
	  if [ -f .dev/cloud.pid ]; then \
	    pid="$$(cat .dev/cloud.pid)"; \
	    if kill -0 "$$pid" 2>/dev/null; then \
	      kill "$$pid" 2>/dev/null || true; \
	      for i in $$(seq 1 20); do \
	        kill -0 "$$pid" 2>/dev/null || break; \
	        sleep 0.2; \
	      done; \
	      echo "Stopped local Cloud (pid $$pid)"; \
	    fi; \
	    rm -f .dev/cloud.pid; \
	  else \
	    echo "No local Cloud pid file (.dev/cloud.pid) found."; \
	  fi

logs: ## Stream project-scoped logs for the local Cloud workload (never uses ambient kubeconfig).
	@test -f "$(HOME)/.kube/hanzo.yaml" || { echo "Local kubeconfig missing; run make start or make local" >&2; exit 1; }
	@set -eu; \
	  kc="$(HOME)/.kube/hanzo.yaml"; \
	  waiting_reason=$$(KUBECONFIG="$$kc" $(HANZO) k8s get pods -n hanzo -l app=cloud \
	    -o jsonpath='{.items[0].status.containerStatuses[0].state.waiting.reason}' 2>/dev/null || true); \
	  phase=$$(KUBECONFIG="$$kc" $(HANZO) k8s get pods -n hanzo -l app=cloud \
	    -o jsonpath='{.items[0].status.phase}' 2>/dev/null || true); \
	  if [ -z "$$phase" ] || [ "$$phase" = "Pending" ] || [ "$$waiting_reason" = "ContainerCreating" ] || [ "$$waiting_reason" = "PodInitializing" ]; then \
	    echo "Cloud pod is still starting ($${waiting_reason:-$${phase:-not scheduled yet}}); waiting up to $(LOGS_WAIT)..."; \
	    KUBECONFIG="$$kc" $(HANZO) k8s wait --for=condition=Ready pod -l app=cloud -n hanzo --timeout="$(LOGS_WAIT)" >/dev/null 2>&1 || true; \
	  fi; \
	  KUBECONFIG="$$kc" $(HANZO) k8s logs deployment/cloud -n hanzo --tail=100

# ── Verification, OpenAPI & Image Targets ──────────────────────────────────────

SMOKE_BASE_URL ?= http://127.0.0.1:36930

smoke: ## Build and run the smoke prober against SMOKE_BASE_URL (default: http://127.0.0.1:36930).
	@if [ "$$(uname -s)" = "Linux" ] && [ -x "$(LOCAL_BIN)/smoke" ] && [ ! "plugin/smoke/main.go" -nt "$(LOCAL_BIN)/smoke" ]; then \
	  SMOKE_BASE_URL="$(SMOKE_BASE_URL)" "$(LOCAL_BIN)/smoke"; \
	else \
	  SMOKE_BASE_URL="$(SMOKE_BASE_URL)" $(GO) run ./plugin/smoke; \
	fi

zipdoc-check: ## Verify lifted handler doc comments match source.
	@sh mk/zipdoc.sh check
	@echo ">> zipdoc: every lifted file matches its source"

closure: ## Write openapi/closure.json witness for all describable OSS apps.
	@$(GO) run ./cmd/closure -write -describable="$(DESCRIBABLE)"

closure-check: ## Verify committed OpenAPI subsets match current dependency graph.
	@$(GO) run ./cmd/closure -describable="$(DESCRIBABLE)"

test: ## Run unit + integration tests across the OSS module.
	$(TEST_ENV) CGO_ENABLED=$(CGO_ENABLED) $(GO) test -tags "$(TEST_TAGS)" ./...

test-fast: ## Run unit tests in short mode.
	$(TEST_ENV) CGO_ENABLED=$(CGO_ENABLED) $(GO) test -short -tags "$(TEST_TAGS)" ./...

vet: ## Run go vet across the OSS module.
	CGO_ENABLED=$(CGO_ENABLED) $(GO) vet -tags "$(TEST_TAGS)" ./...

lint: vet ## Alias for vet.

tidy: ## Run go mod tidy + verify against public Go proxy.
	GOPROXY=https://proxy.golang.org,direct GOSUMDB=sum.golang.org $(GO) mod tidy
	$(GO) mod verify

docker: ## Build the local OSS Cloud image (ghcr.io/hanzoai/cloud:main).
	docker build --build-arg VERSION="$(VERSION)" --build-arg REVISION="$(REVISION)" --build-arg FLEET="$(FLEET)" -t $(DOCKER_IMAGE):$(DOCKER_TAG) .

docker-push: docker ## Push the OSS Cloud image to GHCR.
	docker push $(DOCKER_IMAGE):$(DOCKER_TAG)

compose: apps ## Boot every OSS app plugin standalone and verify router composition.
	@rm -rf $(COMPOSE_DIR) && mkdir -p $(COMPOSE_DIR)
	@printf '%s\n' $(APPS) | xargs -P$(COMPOSE_JOBS) -n1 sh -c '\
	  a=$$0; d=$(COMPOSE_DIR)/$$0; mkdir -p $$d/rt; \
	  out=$$(CLOUD_DATA_DIR=$$d ZIP_RUNTIME_DIR=$$d/rt \
	         CLOUD_LISTEN=:0 CLOUD_ZAP_LISTEN=:0 \
	         CLOUD_HEALTH_LISTEN=:0 CLOUD_ADMIN_LISTEN=:0 \
	         timeout 25 ./bin/$$a 2>&1); rc=$$?; \
	  if printf "%s" "$$out" | grep -q "does not compose"; then \
	    { echo "PANIC $$a"; printf "%s\n" "$$out" | grep -E "zip: (the group|GET|POST|PUT|PATCH|DELETE)" | sed "s/^/    /" | head -4; } > $$d.fail; \
	  elif [ $$rc -ne 124 ]; then \
	    echo "DIED  $$a (rc=$$rc): $$(printf "%s" "$$out" | tail -1 | cut -c1-140)" > $$d.fail; \
	  fi'
	@set -- $(COMPOSE_DIR)/*.fail; \
	if [ -e "$$1" ]; then cat $(COMPOSE_DIR)/*.fail; n=$$(ls $(COMPOSE_DIR)/*.fail | wc -l); \
	  rm -rf $(COMPOSE_DIR); echo ">> compose FAILED: $$n of $(words $(APPS)) apps"; exit 1; \
	else rm -rf $(COMPOSE_DIR); echo ">> compose: $(words $(APPS)) apps boot"; fi

hooks: ## Activate repository git hooks (.githooks/pre-push public-boundary guard).
	git config core.hooksPath .githooks
	@echo "pre-push guard active"

clean: ## Remove build artifacts only (preserves local data/runtime state).
	rm -rf bin dist $(COMPOSE_DIR)
