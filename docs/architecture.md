# Architecture

## Context

One process, one SQLite file. It talks to:

- Senders of webhooks, over HTTP, usually through a reverse proxy that does TLS. They need nothing but the address of an inbox.
- The owner, with a browser, behind a password.
- Targets: programs that get the webhooks. The server calls them by HTTP, or they connect by themselves with `hookhold listen`.

## Components

| Component | Responsible for | May depend on |
|---|---|---|
| `internal/wire` | Keeping the bytes of a request head while the HTTP server parses them, limiting connections | |
| `internal/signature` | Deciding whether a signature fits a body | |
| `internal/guard` | Deciding which addresses may be connected to | |
| `internal/store` | The file: schema, migrations, every query, the queue of deliveries, deleting what is old | `signature` for its result type |
| `internal/intake` | Taking a webhook: limits, signature, storing, answering | `store`, `wire`, `signature` |
| `internal/forward` | Calling targets, retries, order | `store`, `guard` |
| `internal/link` | The connection of `hookhold listen`, both ends | `store`, `forward` |
| `internal/web` | Sign in, the pages | `store`, `signature`, `forward` |
| `internal/server` | Settings, wiring, start and stop | all of them |
| `cmd/hookhold` | Arguments and exit codes | `server`, `link`, `store` |

## Concurrency

Goroutines with an owner that waits for them, and one writer to the file.

- Every write to SQLite goes through one connection. Webhooks that arrive together are stored in one transaction, and each is answered after the commit.
- Reads use other connections and never wait for the writer.
- Every active target with an address has one goroutine that takes deliveries that are due and starts up to four attempts at once, or one when the order counts. It sleeps until something is stored or the next attempt is due.
- One goroutine keeps the time and deletes what is too old, in small steps, so that storing never waits long.

## Data

Everything is in `hookhold.db` in the data directory, which only its owner can read. `PRAGMA user_version` is the version of the format.

| Table | Holds |
|---|---|
| `inboxes` | Name, address, provider, signing secrets, answer |
| `requests` | One row per webhook: number, time, sender address, method, path, size, result of the signature, identifier of the event |
| `contents` | The head and the body of a request, as bytes |
| `targets` | Where an inbox forwards to |
| `deliveries` | One row per request and target, and per replay: state, next attempt |
| `attempts` | One row per call: time, duration, status or error, the start of the answer |
| `refusals` | How many webhooks an inbox refused, by reason |
| `clock` | How long the data is in use, and the time on the wall at the latest look |
| `account`, `sessions` | Hash of the password, hashes of session identifiers |

A migration runs in one transaction, after a copy of the file was made next to it. A file with a newer format is refused and left as it is.

Durability: write ahead log with `synchronous=FULL`, on macOS with `fullfsync`, so a commit returns when the disk has it. A second server on the same directory refuses to start.

## Flows

### A webhook arrives

1. The connection keeps the bytes of the head until the empty line, while the HTTP server parses the same bytes.
2. The key in the path is looked up. Unknown: 404, and nothing is kept.
3. Rate, size and free space are checked, the space right before storing. A refusal is counted for the inbox and answered with 429, 413 or 503.
4. The signature is checked, when the inbox has a provider.
5. The request and a delivery for every target are written in one transaction. With a wrong signature it is stored without deliveries, as long as the inbox does not hold too many of those.
6. After the commit the sender gets its answer. Any fault before that is a 5xx or a closed connection, so the sender knows that it has to try again.

### A delivery

1. The goroutine of the target takes a delivery that is due.
2. It resolves the name, refuses internal addresses, connects to the address that was checked, and sends the method, the query, the headers and the body as they came.
3. A status from 200 to 299 ends it. Anything else plans the next attempt: 13 in all, over about two days. Then it has failed, and waits for a replay.

Every attempt is one call. The HTTP client of Go sends some requests again by itself when a connection breaks, which is switched off here.

A process that dies between the answer of a target and the note of it sends that request again after the start. So a target gets every request at least once, and `Hookhold-Id` is the same each time.

### The connection of `hookhold listen`

The client asks `POST /link/next` with its token and waits up to 25 seconds. The answer is 204, or a line of JSON with the method, path, headers and number of the attempt, followed by the body. The client calls the local program and reports with `POST /link/result`. A client that does not report within four minutes has lost the attempt, and it is planned again. `POST /link/skip` leaves out what waits.

The token is looked up again before every webhook, so a new token ends the connections that wait with the old one.

## Time

Clocks are set, jump and go back. So the age of a request is not the difference of two times on the wall. The server counts how long the data is in use, in `clock`, and every request notes that count. Between two runs at most one day is added. A clock that jumps ahead deletes nothing, and data that was switched off for long stays longer.

The next attempt of a delivery is a time on the wall. When the clock goes back, by more than a minute, all of them go back with it.

## Order and duplicates

- The number of a request is given when it is stored. It is the order of arrival.
- By default a target gets requests in that order, up to four at once, and one that fails is tried later while others go on.
- With `Keep order` a target gets one at a time, and one that fails holds the ones behind it until it succeeds or has used its attempts.
- Senders send again when they missed an answer. Each copy is kept. A copy with a valid signature and the event identifier of an earlier one is marked as a repeat, and a target can be told to skip repeats.

## Threats

| Asset | Entry point | Trust boundary | Threat | Defence |
|---|---|---|---|---|
| Stored webhooks | Any fault of process, disk or power | | A sender got a success for something that is not there | Answer after the commit, one writer, tests that kill the process and fill the disk |
| Disk and memory | `/in/<key>` | Internet | Flood, giant bodies, slow senders, giant heads | Limits on size, rate, storage, memory for bodies in flight, connections and time. A part of the disk is always left free, so that deleting still works. What has a bad signature gets a small part of the storage |
| The way in for webhooks | All paths | Internet | Many connections that say little and hold every place | Everything but a webhook gets a quarter of the places and 10 seconds to arrive. When all places are taken, a new connection takes that of the one that has been without a request for the longest time |
| The internal network | The address of a target, its DNS, its answers | Owner to network | A target that points to, resolves to or redirects to an internal address | The check is on the address of the socket, after resolution, for every attempt. Redirects are never followed. No proxy of the environment is used. Internal addresses need a switch on that target, and link local and metadata addresses stay refused with it |
| The program behind a target | Path and headers of a webhook | Internet to internal program | A sender climbs out of the path of the target, or forges headers that a proxy sets | The path below the address is only passed on when the owner wants it, and never with dot segments. `Forwarded`, `X-Forwarded-*`, `X-Real-IP` and `Hookhold-*` of the sender are not passed on |
| The browser of the owner | Everything in a webhook | Internet to browser | A payload that runs as HTML or script, or that deceives the eye | Pages come from templates that escape. No inline script, `default-src 'none'`. Bodies are downloads with a neutral type. Control and direction characters are shown as escapes |
| The pages | HTTP | Internet | Guessing the password, foreign sites that post forms, foreign names that point here | Argon2id, limit on attempts for each visitor, sessions on the server, cookies that scripts cannot read, check of the origin, only the configured host name is served. The pages can have a listener of their own |
| Secrets | Pages, logs | | A signing secret, a token or an `Authorization` header is seen | Secrets are never sent back to the page. Values of headers and query fields that carry credentials are masked until asked for. Logs have identifiers only |
| The queue of a target | `/link/` | Internet | Reading webhooks with a stolen or guessed token | 256 random bits, only the hash is stored, one token reads one target |
| The file | Other users of the machine | | Reading it | Directory and files are for the owner only |

Out of scope: an attacker who can read the files of the user that runs the server, because secrets have to be usable without a person; somebody who knows the address of an inbox without a provider, who can store what he wants up to the limits; and a sender that never tries again after a refusal.

## Constraints

Linux, macOS and Windows, on x86-64 and ARM64. The budgets are in [brief.md](brief.md#budgets), measured on a Linux worker of GitHub.

## Design tokens

`internal/web/static/tokens.css`.
