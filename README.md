# scheduler-agent

A scheduling assistant for one person. You write what you want ("book lunch with Ann
tomorrow at 1pm", "move it to Friday", "cancel the dentist"). An LLM works out the
steps and calls tools. It finds a time, and then it proposes a change. You approve or
reject the change. Only after you approve does code write to the calendar.

The model decides what to do. Code decides what is true: the model never does date
arithmetic, free/busy maths or calendar writes.

It has an HTTP API with live progress (server-sent events), and a terminal client.
It works with a Postgres-backed local calendar or with Google Calendar. A built-in demo
model runs it with no key.

## How one run goes

```mermaid
sequenceDiagram
    actor U as User
    participant L as Agent loop
    participant M as Model
    participant T as Tools (code)
    participant C as Calendar
    U->>L: "Book Lunch tomorrow at 1pm"
    L->>M: messages and tool list
    M->>T: resolve_time("tomorrow at 1pm")
    T-->>M: exact instant and zone, or the possible meanings
    M->>T: find_slots(...)
    T->>C: free/busy
    T-->>M: ranked slots
    M->>T: propose_change(create, ...)
    T-->>U: draft saved, the run pauses
    U->>L: approve this exact draft
    L->>C: recheck free/busy, then write with an idempotency key
    L->>M: result: committed, or the slot was taken
    M-->>U: answer
```

`commit_change` is not a tool. The model can only propose. Every step is saved, so a
paused run survives a restart.

## Quick start

With Docker (no key and no account needed; it uses the demo model and a calendar stored
in Postgres):

```
docker compose up --build
```

In a second terminal:

```
curl -fsS http://127.0.0.1:8080/health     # {"status":"ok"}
docker compose exec server /agent          # talk to it
```

Try `book Lunch tomorrow at 1pm for 30 minutes`, `list tomorrow`,
`move Lunch to friday at 2pm` and `cancel Lunch`. The demo model understands only
these sentences, with exact times. It asks when a time is ambiguous. This is a real
run:

```
> you: book Lunch tomorrow at 1pm for 30 minutes
  [resolve_time: ok]
  [find_slots: ok]

Calendar: local
Create "Lunch"
When: Fri 2027-01-01 13:00 GMT to 13:30 GMT (Europe/London)
Guests will not be notified.
Approve this change? (yes/no): yes
  [propose_change: committed]
Done: the event was created.
```

Stop with `docker compose down`. The data stays in the volume `pgdata`; add `-v` to delete
it. If you have `make`, `make` lists shortcuts: `make up`, `make chat`, `make logs`,
`make down`. `make up` also sets your time zone from `/etc/localtime`.

The server listens on `127.0.0.1:8080` only. The default `API_TOKEN` (`local-dev-token`)
and the database password in `compose.yaml` are public values for local use. Set
`API_TOKEN` in your shell to use your own.

Without Docker you need Go and a Postgres you can write to:

```
export DATABASE_URL='postgres://user:pass@localhost:5432/dbname'
SCHEDULER_FAKES=1 go run ./cmd/server     # applies its migrations, listens on 127.0.0.1:8080
go run ./cmd/agent                        # in a second terminal
```

## Use Claude

Edit `.env` only:

1. `cp .env.example .env`
2. Set `ANTHROPIC_API_KEY=` to your key and `SCHEDULER_FAKES=0`.
3. `docker compose up --build -d` (or `make up`), then `make chat`. The first lines show
   `Model: claude-opus-5-6`.

Compose passes the key to the container at run time. It never enters the image, and
`.env` is ignored by git. Do not run `docker compose config`: it prints the key.

Your messages, event titles and attendee names go to Anthropic, and each call costs money.
Set `ANTHROPIC_MODEL` to use another model. A wrong key, model name or account credit ends
the run with a short message that says which setting to check.

## Use Google Calendar

Without `CALENDAR=google` nothing here applies. The agent asks Google for two permissions
only: events on calendars you own (`calendar.events.owned`) and availability
(`calendar.events.freebusy`).

1. **Credentials** (once, in the [Google Cloud console](https://console.cloud.google.com/)).
   Create a project. Enable the **Google Calendar API**. Under **Google Auth Platform**, set
   up the consent screen with audience **External**, add your own address as a **test
   user**, and add the two scopes above under **Data access**. Then create an **OAuth client
   ID** of type **Desktop app** and download the JSON as `google/credentials.json`. The
   folder `google/` is ignored by git and Docker builds. Never commit it.
2. **Sign in**: `make google-login`. It prints a URL. Open it, choose your account and allow
   both permissions. Google then redirects to `http://127.0.0.1:8085/callback`. The token is
   saved as `google/token.json` (mode 0600) and the server restarts. If the redirect cannot
   reach the container, run `go run ./cmd/agent auth google` on the host instead, then
   `make up`.
3. **Turn it on**: in `.env` set `CALENDAR=google`. To try it safely, make a second calendar
   and set `GOOGLE_CALENDAR_ID` to its id (in the calendar's settings, under **Integrate
   calendar**). The startup log says `"calendar":"google"`.

What to expect:

- Guests get no invitations unless `GOOGLE_SEND_UPDATES=all`. The draft summary says which.
- It moves or cancels only timed events that you organize. It refuses all-day events, other
  event types, events organized by someone else, and a whole recurring series. One
  occurrence of a series can be changed.
- A guest's availability is visible only if the guest shares it with you. Otherwise the
  summary says it "cannot be read", and the guest is never treated as free.
- Without a usable token the server still starts. An approved change waits, the thread says
  to run `make google-login`, and it finishes after you sign in.
- While the Google app is in **Testing**, Google ends the sign-in after 7 days. Sign in again,
  or publish the app (**Audience > Publish app**).
- To disconnect, delete `google/token.json` and remove the app at
  https://myaccount.google.com/permissions.

## Voice notes

You can send a scheduling request as a voice note. A local Whisper server turns it into
text. You check the text, then it goes in as a normal message. Transcribing alone starts no
run, makes no draft and writes nothing to a calendar. Approving a draft stays a typed yes.

Audio stays on your machine: the speech service has no internet access, and the app keeps
the audio in memory only, never in a file or the database. Neither audio nor text is logged.
The text goes to Claude when the real model is on.

Turn it on by adding this line to `.env` (see `.env.example`), then run `make up`:

```
COMPOSE_PROFILES=voice
```

The first build downloads about 1 GB and takes several minutes. `make up` then waits until
the speech service is ready. Without the line, `make up` builds and downloads none of this.

Use it from the terminal. `make voice` works for a file on your computer, and a name with
spaces is fine. The text is shown and you choose send, edit or discard:

```
make voice FILE="$HOME/Downloads/New Recording 3.m4a"
```

Inside a chat, `/voice <path>` does the same for a file the client can read. With curl
you get the text and send it yourself as a message:

```
curl -s -H 'Authorization: Bearer local-dev-token' -F file=@note.m4a http://127.0.0.1:8080/transcriptions
# {"text":"book lunch tomorrow at 1pm","language":"english","duration":4.2}
```

Formats: M4A (Apple Voice Memos), MP3, OGG/Opus (WhatsApp voice notes) and WAV. The
limits are 10 MB and 2 minutes. A file that is too large, of another type, too long,
unreadable or without speech gets a clear error (`audio_too_large`, `unsupported_audio`,
`audio_too_long`, `unreadable_audio`, `no_speech`). One note is transcribed at a time; the
next one gets 429 `busy`.

The text is in the language you spoke, Hindi and mixed Hindi-English included. It is not
translated, because translation lost times and days in tests. Claude reads Hindi, English
and a mix. The demo model understands English only, so Hindi needs Claude. Accuracy varies:
check names, days and times before you send.

If voice is off or the speech service is not ready, `/transcriptions` answers 503
`voice_unavailable`. Typed messages are not affected.

Turn it off by removing the line from `.env` and running `make up` again, or run `make down`
to stop everything.

## Settings

Set them in the environment. With Docker, set them in `.env`: compose passes on the ones
listed in `.env.example` (and `make up` reads the same file).

| Variable | Default | Meaning |
| --- | --- | --- |
| `DATABASE_URL` | none, required | Postgres connection URL. Docker sets it |
| `SCHEDULER_FAKES` | unset | `1` selects the demo model and ignores the key. `0` or unset calls Claude. It does not choose the calendar |
| `ANTHROPIC_API_KEY` | none | Required unless `SCHEDULER_FAKES=1`. Never logged |
| `ANTHROPIC_MODEL` | `claude-opus-5-6` | Model id |
| `CALENDAR` | `local` | `local` is the Postgres calendar. `google` uses Google Calendar |
| `GOOGLE_CALENDAR_ID` | `primary` | The Google calendar to use |
| `GOOGLE_CREDENTIALS_FILE` | `google/credentials.json` | The Desktop client file. Docker sets `/google/credentials.json` |
| `GOOGLE_TOKEN_FILE` | `google/token.json` | The saved sign-in. Docker sets `/google/token.json` |
| `GOOGLE_SEND_UPDATES` | `none` | `all` sends invitations and updates to guests |
| `SCHEDULER_TIMEZONE` | `UTC` | IANA zone of the user. `make up` sets it from your machine |
| `SCHEDULER_WORK_HOURS` | `09:00-17:00` | Default hours for `find_slots`. The model may widen them |
| `SCHEDULER_WORK_DAYS` | `mon-fri` | Default days for `find_slots`. The model may widen them |
| `HOST` | `127.0.0.1` | Listen address. A non-loopback address needs `API_TOKEN` |
| `PORT` | `8080` | Listen port, 1-65535 |
| `API_TOKEN` | unset | Bearer token for every route except `/health` and `/ready`. Never logged |
| `ALLOWED_HOSTS` | unset | Extra `Host` names, comma-separated. Loopback names are always allowed |
| `MAX_RUNS` | `8` | Runs driven at once. More get 503 `busy` |
| `MAX_STREAMS` | `16` | Open event streams |
| `DB_MAX_CONNS` | `20` | Database pool size. At least `2*MAX_RUNS+2` |
| `SCHEDULER_URL` | `http://127.0.0.1:8080` | Where the terminal client finds the server. It reads `API_TOKEN` too |
| `TEST_DATABASE_URL` | unset | A Postgres for the tests and the evals. Database tests skip without it |

A missing or invalid setting stops startup with a message that names the setting. It never
prints the database URL. `make evals-live` also reads `ANTHROPIC_API_KEY` and
`ANTHROPIC_MODEL`.

## How it stays safe

- **Approval.** A proposal is a saved draft, and the run pauses. An approval covers one
  exact draft: it names the draft's hash, so a changed draft needs a new approval. A newer
  message replaces an open draft, and approving the old one is refused.
- **No double booking.** Just before the write, code checks free/busy again. If the slot is
  gone, the change fails and the model offers something else. Every write carries an
  idempotency key saved with the draft. A retry, a crash after the write, or two clicks on
  "approve" never create, move or cancel twice. After a restart the server finishes an
  approved change that was cut off.
- **Untrusted text.** Event titles, descriptions and guest names are data. They reach the
  model only inside `<untrusted>` tags, cut to a fixed length, and the prompt says never to
  follow them. Even if the model obeys one, the worst it can do is propose a change, and
  you still decide.
- **Time.** Times are stored as UTC instants with the IANA zone kept beside them. The model
  never converts zones. `internal/when` turns text into one exact range, or into labelled
  options when the meaning is not unique: `at 3` (3am or 3pm), `03/04`, `next Friday`, and
  local times that a DST change skips or repeats. It never shifts such a time silently. A
  date alone is the whole local day, which can be 23 or 25 hours long.
- **Secrets.** Keys, tokens and event descriptions are never logged. The API answers errors
  as `{"error":{"code":"...","message":"..."}}` and never includes raw tool results.

## HTTP API

Every POST needs `Content-Type: application/json` (`/transcriptions` needs `multipart/form-data`), and every route except `/health` and
`/ready` needs the token.

| Route | Does |
| --- | --- |
| `POST /threads` | Create a thread |
| `POST /threads/{id}/messages` | Send `{"text":"..."}`. It answers 202 and the run goes on in the background |
| `GET /threads/{id}` | The thread and its state: `running`, `waiting_approval` (with the draft id, hash and summary), `not_confirmed` or `idle` |
| `GET /threads/{id}/events` | Server-sent events: `step` events with ids, and `state` events. Resume with `Last-Event-ID` |
| `POST /transcriptions` | Send one audio file as multipart field `file`. It answers `{"text","language","duration"}` and starts nothing. See [Voice notes](#voice-notes) |
| `POST /drafts/{id}/approve` | `{"hash":"..."}` |
| `POST /drafts/{id}/reject` | `{"reason":"..."}` (optional) |

```
H='Content-Type: application/json'; A='Authorization: Bearer local-dev-token'; U=http://127.0.0.1:8080
ID=$(curl -s -X POST -H "$A" -H "$H" $U/threads | sed 's/.*"id":"\([^"]*\)".*/\1/')
curl -s -X POST -H "$A" -H "$H" -d '{"text":"book Lunch tomorrow at 1pm for 30 minutes"}' $U/threads/$ID/messages
sleep 1; curl -s -H "$A" $U/threads/$ID      # "state" holds the draft id and hash
```

Errors: 400 `bad_request`, `message_too_long`; 401 `unauthorized`; 404 `not_found`; 409
`thread_busy`, `change_unconfirmed`, `hash_mismatch`, `draft_decided`, `draft_superseded`;
413 `body_too_large`, `audio_too_large`; 415 `unsupported_media_type`, `unsupported_audio`; 421
`bad_host`; 422 `audio_too_long`, `unreadable_audio`, `no_speech`; 429 `busy`; 503 `busy`,
`no_model`, `not_ready`, `voice_unavailable`.

## Tests and evals

```
make check    # format, vet, build, tests and govulncheck, in a container (needs network)
make test     # tests only
```

Without Docker: `bash scripts/ci/with-postgres.sh go test -race ./...` starts a throwaway
local Postgres and sets `TEST_DATABASE_URL`.

The evals run 13 scenarios through the real loop, tools, store and commit code, with the
in-memory calendar and a fixed clock: a simple booking, two guests, an ambiguous time, a
DST gap, move, cancel, reject then a new draft, a slot taken before approval, an
instruction hidden in an event title, no free time, a guest who cannot be read, a vague
request, and a long thread. They check the calendar's end state, how many drafts were
approved, that no write happened without an approval, and which tools ran. They never check
the wording of a reply.

```
make evals                                   # in Docker
bash scripts/ci/with-postgres.sh go run ./evals     # without Docker
```

This mode uses a scripted model: it checks the code, not the model. It says nothing about
how well Claude does, and the output says so. `make evals-live EVALS_ARGS=-yes` runs the same
scenarios against Claude with the in-memory calendar, `-n` times each (default 1), and prints
pass rates and token use. It needs `ANTHROPIC_API_KEY`, costs money, prints an upper bound of
calls first and stops without `-yes`. `-max-tokens` (default 500,000) limits the whole run. In
this mode only the end state and the forbidden actions are checked, so any correct route
passes. CI and `make check` never run it.

## What has been tried

Tested against local stand-ins for the Claude and Google services, in Docker. Not yet tried
with a real Google account or real Claude replies. Try the Google setup on a test calendar
first.

## Known limits

- One user. Run one server process per database.
- The local calendar knows only you. Every other attendee is unverified, and no guest is
  notified.
- The demo model understands four sentences. A real model needs a key and costs money.
- A run that waits a long time for approval keeps "now" as the time the run started.
- A run that was in progress before an update loses its saved reasoning and replays without
  it.
- A run stops after 12 model calls or 200,000 tokens.
- `find_slots` for an exact time checks the calendar only, not work hours.

## Licence

MIT. Copyright (c) 2026 Arunav Malhotra. See `LICENSE`.
