# scheduler-agent

An LLM agent that takes natural-language scheduling requests, checks calendar
availability, and creates, moves or cancels events over multi-turn conversations.
The model decides what to do. Code decides what is true.

This is an early scaffold: the server boots, applies its database migrations and
serves `GET /health`. The agent itself comes later.

## Run

```
make up       # build and start
make health   # {"status":"ok"}
make logs     # follow the logs
make down     # stop, keep the data
```

The commands need only Docker. `make` lists them all. Without `make`, use
`docker compose up --build`.

Compose starts the server and Postgres with no `.env` and no credentials. It sets
`SCHEDULER_FAKES=1`. The server listens only on `127.0.0.1:${PORT:-8080}`. The
database port is not published. The database password in `compose.yaml` is a fixed
value for local use only.

Data lives in the named volume `pgdata`. It survives `docker compose down`. Use
`docker compose down -v` to delete it.

To run without Docker, start Postgres and run:

```
DATABASE_URL='postgres://user:pass@localhost:5432/dbname' go run ./cmd/server
```

## Settings

| Variable | Default | Meaning |
| --- | --- | --- |
| `HOST` | `127.0.0.1` | Listen address |
| `PORT` | `8080` | Listen port, 1-65535 |
| `DATABASE_URL` | none, required | Postgres connection URL |
| `SCHEDULER_FAKES` | unset | `1` selects the in-memory calendar and scripted model |

A missing or invalid setting stops startup with an error that names the setting. It
never prints the database URL.

## Test

```
make check    # format, vet, build and tests, in a container
make test     # tests only
```

With Go and Postgres installed, `bash scripts/ci/with-postgres.sh go test -race ./...`
runs the tests directly.

`with-postgres.sh` starts a throwaway local Postgres and sets `TEST_DATABASE_URL`.
Database tests skip when that variable is unset.

## Time resolution

`internal/when` turns an English time expression into one exact UTC range (with the IANA zone), or into labelled options when the meaning is not unique. It never guesses.

- Forms: ISO dates and date-times, `today`, `tomorrow`, weekdays, `this`/`next` with a weekday or `week`, `in N minutes|hours|days|weeks`, month and day, `3pm`, `15:30`, `noon`, ranges such as `2-4pm`, `morning`/`afternoon`/`evening`, and an optional trailing zone such as `Europe/London`.
- Ambiguous: `at 3` (03:00 or 15:00), `03/04` (3 April or 4 March), `next Friday` (coming Friday or Friday of next week), and local times a DST change skips or repeats.
- A date alone is the whole local day, so it can be 23 or 25 hours long. A single time is a point: `Start == End`. A time with no date means its next occurrence.
- Errors are typed: not understood (with examples), invalid date, unknown zone.
