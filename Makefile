# Needs only Docker. Run `make` to list the commands.
.DEFAULT_GOAL := help
# dotenv NAME: the last NAME=value line of .env, or empty. The file is read, not
# included: it holds the API key, and make would interpret $ and # in it.
dotenv = $(shell sed -n 's/^$(1)=//p' .env 2>/dev/null | tail -n 1 | tr -d '\r')
# A value in the shell wins, then one in .env, then the default.
PORT ?= $(or $(call dotenv,PORT),8080)
export PORT
# The default zone is the user's, read from the /etc/localtime link. Empty when unreadable: the server then uses UTC.
SCHEDULER_TIMEZONE ?= $(or $(call dotenv,SCHEDULER_TIMEZONE),$(shell readlink /etc/localtime 2>/dev/null | sed -n 's|.*zoneinfo/||p'))
export SCHEDULER_TIMEZONE

# The server runs as your user, so it can read and replace the token in ./google.
RUN_AS ?= $(shell id -u):$(shell id -g)
export RUN_AS
# The host port for the Google sign-in redirect. It is published on 127.0.0.1 only.
GOOGLE_PORT := 8085

CHECK := docker run --rm -v "$(CURDIR)":/src:ro -v scheduler-agent-go-cache:/cache scheduler-agent-check

.PHONY: google-login help up down logs ps health chat voice test check check-image generate evals evals-live

SQLC_VERSION := v1.30.0
GOVULNCHECK_VERSION := v1.11.0

help: ## List the commands
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F ':.*## ' '{printf "  make %-8s %s\n", $$1, $$2}'

up: ## Build and start the app in Docker
	docker compose up --build -d --wait
	@echo "Running at http://127.0.0.1:$(PORT)"

google-login: ## Sign in to Google once (needs google/credentials.json), then restart with the new settings
	docker compose build server
	docker compose run --rm --no-deps -p 127.0.0.1:$(GOOGLE_PORT):$(GOOGLE_PORT) --entrypoint /agent server auth google -listen 0.0.0.0:$(GOOGLE_PORT)
	$(MAKE) up

down: ## Stop the app and keep its data
	docker compose --profile voice down

logs: ## Follow the app's logs
	docker compose logs -f server

chat: ## Talk to the running app in a terminal
	docker compose exec server /agent

# The path is made absolute first: Docker reads a relative -v source as a volume
# name. A leading ~/ is expanded here, because the shell does not do it inside quotes.
voice: ## Send a voice note: make voice FILE="path/to/note.m4a"
	@f="$$FILE"; case "$$f" in "~/"*) f="$$HOME/$${f#"~/"}";; esac; \
	test -n "$$f" || { echo 'Usage: make voice FILE="path/to/note.m4a"'; exit 2; }; \
	test -f "$$f" || { echo "No such file: $$f"; exit 2; }; \
	abs="$$(cd "$$(dirname "$$f")" && pwd)/$$(basename "$$f")"; \
	case "$$abs" in *:*) echo "The path has a colon, which Docker cannot mount. Rename the file: $$abs"; exit 2;; esac; \
	docker compose run --rm --no-deps -v "$$abs:/voice/note:ro" -e SCHEDULER_URL=http://server:8080 --entrypoint /agent server voice /voice/note

ps: ## Show the running containers
	docker compose ps

health: ## Check that the app answers
	@curl -fsS http://127.0.0.1:$(PORT)/health && echo

test: check-image ## Run the tests with the race detector and a throwaway Postgres
	$(CHECK) bash scripts/ci/with-postgres.sh go test -race ./...

check: check-image ## Check formatting, vet, build, tests and known vulnerabilities (needs network)
	$(CHECK) bash -c 'files=$$(gofmt -l .); test -z "$$files" || { echo "needs gofmt: $$files"; exit 1; }; go vet ./... && go build ./... && bash scripts/ci/with-postgres.sh go test -race ./... && go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...'

evals: check-image ## Run the scenarios with the scripted model (no key, no cost)
	$(CHECK) bash scripts/ci/with-postgres.sh go run ./evals $(EVALS_ARGS)

# The key is read from the shell or .env and passed by name: it is never on a command line.
evals-live: export ANTHROPIC_API_KEY := $(or $(ANTHROPIC_API_KEY),$(call dotenv,ANTHROPIC_API_KEY))
evals-live: export ANTHROPIC_MODEL := $(or $(ANTHROPIC_MODEL),$(call dotenv,ANTHROPIC_MODEL))
evals-live: check-image ## Run the scenarios against Claude (costs money; add EVALS_ARGS=-yes)
	@docker run --rm -e ANTHROPIC_API_KEY -e ANTHROPIC_MODEL -v "$(CURDIR)":/src:ro -v scheduler-agent-go-cache:/cache scheduler-agent-check bash scripts/ci/with-postgres.sh go run ./evals -live $(EVALS_ARGS)

generate: ## Regenerate the store's sqlc code (pinned version)
	go run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION) generate -f internal/store/sqlc.yaml

check-image:
	@docker build -q -t scheduler-agent-check -f scripts/ci/check.Dockerfile scripts/ci >/dev/null
