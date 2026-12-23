.PHONY: fe-test fe-build fe-e2e build dev fixtures sim sim-server

dev:
	docker compose -f compose.dev.yaml up -d
	cd ui && npm run dev

fixtures:
	./scripts/fixtures.sh

# Dev server against ui/sim/, the fake daemon. No container, no fixtures. Needs Node >= 23.6.
# Knobs: TM_SIM_SEED, TM_SIM_COUNT, TM_SIM_SPEED, TM_SIM_PORT.
sim:
	node ui/sim/server.ts & pid=$$!; trap 'kill $$pid 2>/dev/null' EXIT INT TERM; \
	cd ui && TM_RPC_TARGET=http://localhost:$${TM_SIM_PORT:-9092} TM_RPC_AUTH= npm run dev

# Just the fake daemon, for curl or a second UI process.
sim-server:
	node ui/sim/server.ts

fe-test:
	cd ui && npm run test

fe-e2e:
	cd ui && npm run e2e

# vite builds into backend/dist (main.go embeds it) with emptyOutDir:false so the tracked .gitkeep survives; the
# stale build is cleared here instead, everything but .gitkeep, so an old hashed bundle never stays embedded.
fe-build:
	find backend/dist -mindepth 1 ! -name '.gitkeep' -delete
	cd ui && npm ci && npm run build

build: fe-build

# ship:begin (owned by ship init)
# The gate: everything CI checks, configured in ship.yaml. ship's branch stable (the newest master its CI passed), as
# the pre-push hook and the workflows run it: its sha asked of GitHub (a proxy lags on @stable). A local ship:
# SHIP_CMD=<go-installed binary>, one name for here and the hook, so make check and the push gate never run different
# ships.
# Exactly refs/heads/stable (ls-remote matches by suffix), a 40-hex sha or nothing runs, as in the workflows.
SHIP_CMD ?= sha=$$(git ls-remote https://github.com/trick77/ship refs/heads/stable | \
		awk '$$2 == "refs/heads/stable" { print $$1 }'); \
	echo "$$sha" | grep -Eqx '[0-9a-f]{40}' || \
		{ echo "cannot resolve ship's stable on GitHub: '$$sha' (git ls-remote, error above)"; exit 1; }; \
	go run github.com/trick77/ship@$$sha

.PHONY: check hooks lint

check:
	$(SHIP_CMD) check

hooks:
	$(SHIP_CMD) hooks

# Quick lint while editing, at the version check runs.
lint:
	$(SHIP_CMD) lint
# ship:end
