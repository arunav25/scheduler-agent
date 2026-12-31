# scheduler-agent

An LLM agent that takes natural-language scheduling requests, checks calendar
availability, and creates, moves or cancels events over multi-turn conversations.
The model decides what to do. Code decides what is true.

The server offers an HTTP API with live progress (server-sent events), and
`agent` is a terminal client of it. With `SCHEDULER_FAKES=1` a small demo model
stands in for a real one. With a key and `SCHEDULER_FAKES=0` the same loop calls
Claude (see "Use the real model").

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
database port is not published. The database password and the default
`API_TOKEN` (`local-dev-token`) in `compose.yaml` are public values for local use
only. Set `API_TOKEN` in your shell to use your own.

`make up` sets `SCHEDULER_TIMEZONE` to your machine's zone (from `/etc/localtime`)
when you have not set it. If it cannot read the zone, the server uses UTC.

Data lives in the named volume `pgdata`. It survives `docker compose down`. Use
`docker compose down -v` to delete it.

To run without Docker, start Postgres and run:

```
DATABASE_URL='postgres://user:pass@localhost:5432/dbname' go run ./cmd/server
```

## Use the real model

By default Docker runs the demo model. To call Claude instead, edit `.env` only:

1. `cp .env.example .env`
2. In `.env`, set `ANTHROPIC_API_KEY=` to your key and `SCHEDULER_FAKES=0`.
3. `make up` (or `docker compose up --build -d --wait`).
4. `make chat`. The first lines show `Model: claude-opus-5-6`.

To go back to the demo model, set `SCHEDULER_FAKES=1` in `.env` and run `make up`.
Compose passes the key to the container at run time only. It never enters the
image. `.env` is ignored by git. Do not run `docker compose config`: it prints the
key.

With the real model, your messages, event titles and attendee names go to
Anthropic, and each call costs money. The default model `claude-opus-5-6` needs
an Anthropic account with 30-day data retention. Set `ANTHROPIC_MODEL` in `.env`
to use another model. If the key, the model name or the account credit is wrong,
the run ends with a short message that says which setting to check.

The tests use only the demo model and a local test server. The live path has not been run
yet, so try it once with your own key. A run that was in progress before an
update loses its saved reasoning and replays without it. In a run that waits a long
time for approval, "now" is the time the run started.

## Try it

Start the app (`make up`). Every POST needs `Content-Type: application/json`, and
every route except `/health` and `/ready` needs the token.

```
export T=local-dev-token
H='Content-Type: application/json'
A="Authorization: Bearer $T"
U=http://127.0.0.1:8080

# 1. Create a thread.
ID=$(curl -s -X POST -H "$A" -H "$H" $U/threads | sed 's/.*"id":"\([^"]*\)".*/\1/')

# 2. Post a message. It answers 202 at once. The run goes on in the background.
curl -s -X POST -H "$A" -H "$H" -d '{"text":"book Lunch tomorrow at 1pm for 30 minutes"}' $U/threads/$ID/messages

# 3. Read the thread. After a second, "state" is waiting_approval and holds the draft
#    with its id, hash and summary.
curl -s -H "$A" $U/threads/$ID

# 4. Approve that exact draft. Use the draft id and hash from step 3.
curl -s -X POST -H "$A" -H "$H" -d '{"hash":"HASH"}' $U/drafts/DRAFT_ID/approve
#    To reject: POST $U/drafts/DRAFT_ID/reject with {"reason":"too early"}

# 5. See the result: the thread has the answer, and the calendar has the event.
curl -s -X POST -H "$A" -H "$H" -d '{"text":"list tomorrow"}' $U/threads/$ID/messages
sleep 1; curl -s -H "$A" $U/threads/$ID
```

The demo model understands: `book Lunch tomorrow at 1pm for 30 minutes`,
`list tomorrow`, `move Lunch to friday at 2pm` and `cancel Lunch`. Times must be
exact. It asks when a time is ambiguous, and says so when it does not understand.
A move or cancel finds the event by title in this week and next week. Moving or
cancelling also needs approval.

### Events

`GET /threads/{id}/events` streams server-sent events. `step` events carry the
id of a saved step: a user message, assistant text, or a tool name with its status
or error code. Raw tool results are never sent. A `state` event has no id and
tells what is true now: `running`, `waiting_approval` (with the draft),
`not_confirmed` or `idle` (with the last outcome). Comment lines keep the
connection alive.

```
curl -N -H "$A" $U/threads/$ID/events
curl -N -H "$A" -H 'Last-Event-ID: 12' $U/threads/$ID/events   # steps after id 12
```

A new stream replays the steps after `Last-Event-ID`, sends the current state, and
then follows live. A client that disconnects does not stop its run. After a
restart the server finishes approved changes and resumes unfinished runs. A draft
that waits for approval stays, and can still be approved.

### Errors

Errors look like `{"error":{"code":"...","message":"..."}}`.

| Status | Codes |
| --- | --- |
| 400 | `bad_request`, `message_too_long` (a body has unknown fields, or the text is empty or over 4000 characters) |
| 401 | `unauthorized` (missing or wrong token) |
| 404 | `not_found` (unknown or malformed id) |
| 409 | `thread_busy`, `change_unconfirmed`, `hash_mismatch`, `draft_decided`, `draft_superseded` |
| 413 | `body_too_large` (over 64 KiB) |
| 415 | `unsupported_media_type` |
| 421 | `bad_host` (Host is not localhost, 127.0.0.1, ::1 or in `ALLOWED_HOSTS`) |
| 503 | `busy` (run or stream cap), `no_model` (no model configured), `not_ready` |

An approval covers one exact draft. If a newer message replaced the draft, approving
it returns 409 `draft_superseded`.

## Use Google Calendar

The agent can use a real Google Calendar instead of the local one. Sign in once; the
server then reads and changes your events. Without `CALENDAR=google` nothing changes.

The agent asks Google for two permissions only: events on calendars you own
(`calendar.events.owned`) and availability (`calendar.events.freebusy`).

### 1. Create the Google credentials

You need a Google account. You do this once, in the Google Cloud console. It costs
nothing for this use.

1. Open https://console.cloud.google.com/ and sign in. Create a project with the
   project picker at the top: **New project**, any name, **Create**. Select it.
2. Enable the API. Open **APIs & Services > Library**, search for **Google Calendar
   API**, open it and click **Enable**.
3. Set up the consent screen. Open **Google Auth Platform** (or **APIs & Services >
   OAuth consent screen**) and click **Get started**. Give it any app name and your
   email as the support email. Choose **External** as the audience. Add your email as
   the contact and finish.
4. Add yourself as a test user. Under **Audience**, find **Test users**, click **Add
   users**, and enter the Google address you will sign in with. Keep the app in
   **Testing**.
5. Add the permissions. Under **Data access**, click **Add or remove scopes**. Add
   `.../auth/calendar.events.owned` and `.../auth/calendar.events.freebusy`. Paste them
   in the box under "Manually add scopes" if they are not in the list. Save.
6. Create the client. Under **Clients** (or **APIs & Services > Credentials > Create
   credentials > OAuth client ID**), choose application type **Desktop app**, any name,
   **Create**. Click **Download JSON**.
7. Save the file as `google/credentials.json` in this repository. The folder `google/`
   is ignored by git and by Docker builds. Never commit this file, and never put it
   in an image.

### 2. Sign in

```
make google-login
```

It builds the image, then runs a one-off container with your `google/` folder
mounted. It prints a URL. Open the URL in your browser, choose your account, and
allow both permissions. Google then sends the browser to
`http://127.0.0.1:8085/callback`. The container publishes that port on `127.0.0.1`
only. The sign-in uses a random state and PKCE. It saves `google/token.json` with mode
0600. When it ends, `make up` restarts the server so that it sees the new settings.

If you untick a permission, or Google sends no refresh token, nothing is saved and
the message says what to do. To sign in again, run `make google-login` again.

Use `make up`, not plain `docker compose up`: `make` runs the container as your own
user, so that it can read and replace the token file.

**If the redirect cannot reach the container** (for example Docker runs on another
machine), sign in on the host instead. It needs Go:

```
go run ./cmd/agent auth google     # reads google/credentials.json, writes google/token.json
```

Then `make up`. The token file in `google/` is mounted into the container.

### 3. Turn it on

In `.env` (copy `.env.example` first) set `CALENDAR=google`. To try it safely, make a
second calendar in Google Calendar, copy its **Calendar ID** from its settings under
**Integrate calendar**, and set `GOOGLE_CALENDAR_ID` to it. Run `make up`. The startup
log says `"calendar":"google"`.

With a separate test calendar, only that calendar's events count as busy. A guest's
availability is visible only when the guest shares it with you; otherwise the summary
says it "cannot be read".

### What to expect

- Guests get no invitations or updates unless `GOOGLE_SEND_UPDATES=all`. The draft
  summary says which applies.
- The agent moves or cancels only normal timed events that you organize. It refuses
  all-day events, other event types, events organized by someone else, and a whole
  recurring series. One occurrence of a series can be changed, and the summary says
  "Only this occurrence."
- A retry never creates, moves or cancels twice.
- Without a usable token the server still starts and `/health` answers. A change you
  approved waits, and the thread state says to run `make google-login`. It finishes
  after you sign in.
- While the Google app is in **Testing**, Google ends the sign-in after 7 days. Run
  `make google-login` again, or publish the app (**Audience > Publish app**) to avoid
  this.
- To disconnect, delete `google/token.json` and remove the app at
  https://myaccount.google.com/permissions.

### Not verified yet

The tests use a local test server. These steps have not been run with a real account: the real Google sign-in, `make google-login`,
the Docker mount, and any live call. The first live run should also confirm that Google
accepts `If-Match` on the move (a PATCH) and that the two permissions are enough for
every call. Try it on a test calendar first.

## Terminal client

`agent` is a client of the server. It needs `SCHEDULER_URL` (default
`http://127.0.0.1:8080`) and `API_TOKEN`. It prints the thread id, shows the draft
summary, and asks `yes` or `no`. Only `yes` approves. Enter alone asks again, and
`no` may give a reason. It prints the model and the time zone the server uses. Ctrl-C ends it at
once, even at a prompt; a waiting draft stays pending, and it prints how to continue
the thread. At the end of input the draft stays pending too. When an approved change
is not confirmed by the calendar yet, it says so and returns to the prompt.

```
make chat                                  # opens it in the running container
docker compose exec server /agent          # the same, without make
docker compose exec server /agent -thread THREAD_ID   # continue a thread
```

Without Docker: `go run ./cmd/agent` with `API_TOKEN` set as the server has it.

## Calendar changes

The model can only propose a create, move or cancel. A proposal saves a draft and
pauses the run. The user approves or rejects it through the API or the terminal
client, and only then does code write the calendar. A rejection reason goes back to
the model.

By default the calendar is local, stored in Postgres, and survives a restart. It knows
only the user: every other attendee is unverified, and no guest is notified. With
`CALENDAR=google` it is a Google Calendar (see "Use Google Calendar"). Run one server
process per database. The server finishes any approved change whose write
was interrupted, at start and then about every minute.

## Settings

| Variable | Default | Meaning |
| --- | --- | --- |
| `HOST` | `127.0.0.1` | Listen address. A non-loopback address needs `API_TOKEN`, or startup fails |
| `API_TOKEN` | unset | Bearer token for every route except `/health` and `/ready`. Never logged |
| `ALLOWED_HOSTS` | unset | Extra `Host` names, comma-separated. Loopback names are always allowed |
| `DB_MAX_CONNS` | `20` | Database pool size. At least `2*MAX_RUNS+2` |
| `MAX_RUNS` | `8` | Runs driven at once. More get 503 `busy` |
| `MAX_STREAMS` | `16` | Open event streams |
| `PORT` | `8080` | Listen port, 1-65535 |
| `DATABASE_URL` | none, required | Postgres connection URL |
| `SCHEDULER_FAKES` | unset | `1` selects the demo model and ignores the key. `0` or unset calls the real model. It does not choose the calendar: see `CALENDAR` |
| `CALENDAR` | `local` | `local` is the Postgres calendar. `google` uses Google Calendar. Another value stops startup |
| `GOOGLE_CALENDAR_ID` | `primary` | The Google calendar to use. Try a separate test calendar first |
| `GOOGLE_CREDENTIALS_FILE` | `google/credentials.json` | The Desktop client file. Docker sets `/google/credentials.json` |
| `GOOGLE_TOKEN_FILE` | `google/token.json` | The saved sign-in, mode 0600. Docker sets `/google/token.json` |
| `GOOGLE_SEND_UPDATES` | `none` | `all` sends invitations and updates to guests. Anything else but `none` stops startup |
| `ANTHROPIC_API_KEY` | none | Required unless `SCHEDULER_FAKES=1`. Never logged |
| `ANTHROPIC_MODEL` | `claude-opus-5-6` | Model id |
| `SCHEDULER_TIMEZONE` | `UTC` | IANA zone of the user. The agent prompt uses it. Unset logs one warning |
| `SCHEDULER_WORK_HOURS` | `09:00-17:00` | Default hours for `find_slots`. The model may widen them |
| `SCHEDULER_WORK_DAYS` | `mon-fri` | Default days for `find_slots`. The model may widen them |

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

## Store

`internal/store` keeps threads, runs, run steps and approvals in Postgres. The
database enforces the rules: one active run per thread, one pending draft per run,
and a unique idempotency key. State changes are compare-and-set on the current
status. Migrations are embedded, append-only SQL files in `internal/store/migrations`.

### Regenerate store code

The query code in `internal/store/db` is generated by sqlc and committed. After you
change a migration or a file in `internal/store/queries`, run:

```
make generate
```

It runs the pinned sqlc version (`SQLC_VERSION` in the `Makefile`, no install needed
and `go.mod` is not changed). Commit the result.

## Agent loop

`internal/agent` runs a plain tool-calling loop over `internal/llm.Model`. The
tools are `resolve_time`, `find_slots` and `list_events`, all read-only.
`find_slots` and `list_events` accept only a range that `resolve_time` returned
earlier in the thread. Event text reaches the model only inside
`<untrusted>` tags, cut to a fixed length. Each model reply and each tool
result is saved as a run step. A run stops after 12 model calls or 200,000
tokens (cached input counts), and `Resume` continues an interrupted run without repeating a saved
step.

The real model answers with a reasoning block that the loop saves with the reply
and sends back unchanged within the same run, never to the user and never in a
log. Later runs get text and tool calls only. The system prompt is constant and
each user message starts with the time the run began, so a request is the previous
one plus new messages. A reply that is cut off, refused, empty or ends in an
unknown way stops the run with its own text, and no tool runs. Retries on rate
limits, overload and network errors are the SDK's own: 2, with backoff, inside the
120 s call timeout.

The loop saves every fixed text, such as a limit or a failure, as an assistant
message, so a client can read it after the call has ended. For an exact time,
`find_slots` says whether that one time is free. It does not check work hours or
the quarter-hour grid.
