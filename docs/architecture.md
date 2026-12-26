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
| `internal/share` | Dividing the memory for bodies among inboxes and visitors, telling visitors apart | |
| `internal/signature` | Deciding whether a signature fits a body | |
| `internal/guard` | Deciding which addresses may be connected to | |
| `internal/store` | The file: schema, migrations, every query, the queue of deliveries, deleting what is old | `signature` for its result type |
| `internal/intake` | Taking a webhook: limits, signature, storing, answering | `store`, `wire`, `share`, `signature` |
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
| `holdings` | How many requests an inbox holds and how much room they take, by result of the signature. Triggers keep it |
| `clock` | How long the data is in use, and the time on the wall at the latest look |
| `account`, `sessions` | Hash of the password, hashes of session identifiers |

A migration runs in one transaction, after a copy of the file was made next to it. A file with a newer format is refused and left as it is.

Durability: write ahead log with `synchronous=FULL`, on macOS with `fullfsync`, so a commit returns when the disk has it. A second server on the same directory refuses to start.

## Flows

### A webhook arrives

1. The connection keeps the bytes of the head until the empty line, while the HTTP server parses the same bytes.
2. The key in the path is looked up. Unknown: 404, and nothing is kept.
3. Up to 16 KB of the body are read without taking anything. A larger body then takes memory for all that it announced, from the part of its visitor in the share of the inbox, or waits for it. While somebody waits, a body in his way that stands still for a second has to go.
4. The signature is checked, when the inbox has a provider. Only now it is known whether a stranger sent it, and one of two rates is spent: that for bad signatures, or that for everything else.
5. The storage has to have room for it. A refusal is counted for the inbox and answered with 429, 413 or 503, and takes nothing from what is left. The request and a delivery for every target are written in one transaction. With a wrong signature it is stored without deliveries, as long as the inbox does not hold too many of those.
6. After the commit the sender gets its answer. Any fault before that is a 5xx or a closed connection, so the sender knows that it has to try again.

### A delivery

1. The goroutine of the target takes a delivery that is due.
2. It resolves the name, refuses internal addresses, connects to the address that was checked, and sends the method, the query, the headers and the body as they came.
3. A status from 200 to 299 ends it. Anything else plans the next attempt: 13 in all, over about two days. Then it has failed, and waits for a replay.

Every attempt is one call. The HTTP client of Go sends some requests again by itself when a connection breaks, which is switched off here.

A process that dies between the answer of a target and the note of it sends that request again after the start. So a target gets every request at least once, and `Hookhold-Id` is the same each time.

### The connection of `hookhold listen`

The client asks `POST /link/next` with its token and waits up to 25 seconds. The answer is 204, or a line of JSON with the method, path, headers and number of the attempt, followed by the body. The client calls the local program and reports with `POST /link/result`. A client that does not report within four minutes has lost the attempt, and it is planned again. `POST /link/skip` leaves out what waits.

The token is looked up before anything of the request is read, and again before every webhook, so a new token ends the connections that wait with the old one. When a request is deleted while it is under way, its attempt ends at once and the next one goes out.

## Time

Clocks are set, jump and go back. So the age of a request is not the difference of two times on the wall. The server counts how long the data is in use, in `clock`, and every request notes that count. Between two runs at most one day is added. A clock that jumps ahead deletes nothing, and data that was switched off for long stays longer.

The next attempt of a delivery is a time on the wall. When the clock goes back, by more than a minute, all of them go back with it. One that is more than 24 hours away was planned by a clock that was wrong, and becomes due.

## Order and duplicates

- The number of a request is given when it is stored. It is the order of arrival.
- By default a target gets requests in that order, up to four at once, and one that fails is tried later while others go on.
- With `Keep order` a target gets one at a time, and one that fails holds the ones behind it until it succeeds or has used its attempts.
- Senders send again when they missed an answer. Each copy is kept. A copy with a valid signature and the event identifier of an earlier one is marked as a repeat, and a target can be told to skip repeats.

## Threats

| Asset | Entry point | Trust boundary | Threat | Defence |
|---|---|---|---|---|
| Stored webhooks | Any fault of process, disk or power | | A sender got a success for something that is not there | Answer after the commit, one writer, tests that kill the process and fill the disk |
| Disk and memory | `/in/<key>` | Internet | Flood, giant bodies, slow senders, giant heads | Limits on size, rate, storage, memory for bodies in flight, connections and time, with a [share](#shares) for each inbox. A part of the disk is always left free, so that deleting still works. What has a bad signature gets a small part of the storage |
| The way in for webhooks | All paths | Internet | Many connections that say little and hold every place | A connection only keeps its place while it is claimed: by a session, a token, a body that got memory, or a request that is complete. When all places are taken, a new connection takes that of the one that nobody has claimed for the longest time. Whoever is not known has 10 seconds |
| The internal network | The address of a target, its DNS, its answers | Owner to network | A target that points to, resolves to or redirects to an internal address | The check is on the address of the socket, after resolution, for every attempt. Redirects are never followed. No proxy of the environment is used. Internal addresses need a switch on that target, and link local and metadata addresses stay refused with it |
| The program behind a target | Path and headers of a webhook | Internet to internal program | A sender climbs out of the path of the target, or forges headers that a proxy sets | The path below the address is only passed on when the owner wants it, and never with dot segments. `Forwarded`, `X-Forwarded-*`, `X-Real-IP` and `Hookhold-*` of the sender are not passed on |
| The browser of the owner | Everything in a webhook | Internet to browser | A payload that runs as HTML or script, or that deceives the eye | Pages come from templates that escape. No inline script, `default-src 'none'`. Bodies are downloads with a neutral type. Control and direction characters are shown as escapes |
| The pages | HTTP | Internet | Guessing the password, foreign sites that post forms, foreign names that point here | Argon2id, limit on attempts for each visitor, sessions on the server, cookies that scripts cannot read, check of the origin, only the configured host name is served. The pages can have a listener of their own |
| Secrets | Pages, logs | | A signing secret, a token or an `Authorization` header is seen | Secrets are never sent back to the page. Values of headers and query fields that carry credentials are masked until asked for. Logs have identifiers only |
| The queue of a target | `/link/` | Internet | Reading webhooks with a stolen or guessed token | 256 random bits, only the hash is stored, one token reads one target |
| The file | Other users of the machine | | Reading it | Directory and files are for the owner only |

Out of scope: an attacker who can read the files of the user that runs the server, because secrets have to be usable without a person; somebody who knows the address of an inbox without a provider, who can store what he wants up to the [shares](#shares); and a sender that never tries again after a refusal.

## Shares

Nothing that is shared is taken by a request before it is known who it belongs to. What strangers can take is a share for each inbox, apart from what verified senders and people who are signed in use.

| Shared | All of it | What a stranger can take | What is kept apart |
|---|---|---|---|
| Connections | 2000 | Any, until somebody needs one: then the one goes that nobody has claimed for the longest time. A small webhook is complete long before its turn comes | Claimed ones: at most 1024 by large bodies, 250 by sessions, 250 by tokens. So at least 476 can be given away |
| Memory for heads that are not complete | 32 MB | Any, until it is full: then the largest goes | |
| Waiting for a body of up to 16 KB | | Nothing but the connection | |
| Memory for larger bodies | 128 MB, or four of the largest | Three quarters for each inbox, and two thirds of that for each visitor. It is taken for the length that was announced, once 16 KB really came. A body counts for at least 128 KB. Who waits gets it in this order: the visitor that holds the least, then the smaller body. A body goes when it is in the way and was too slow for a second: under 32 KB a second, or so slow that it would not be complete within the minute | Room for one of the largest bodies of another visitor, and for one of another inbox |
| Time for a body | | 10 seconds, and one more for each 32 KB that came, up to 60. Waiting for memory comes on top, up to 30 | |
| Processor for signatures | | Two checks at once for each inbox. A check goes over the body once for each secret, and looks at no more than ten signatures | |
| Rate | `--rate` for each inbox | The rate for bad signatures, or that of an inbox that checks none | The rate of an inbox for valid signatures |
| Room for bad signatures | 1/20 of the storage, at most 64 MB and 1000 requests for each inbox | All of it | |
| Room for requests that nobody checked | 3/4 of the storage, with the bad signatures | A half for each inbox | A quarter for valid signatures |
| Free space between two looks at the disk, a second | What is free | What is stored counts, what is refused does not | |
| Writing to the disk | One writer | As much as the rates let through, and refusals as one row for each reason every five seconds | |
| Places for visitors without a session | 250 | One for each request, once all of it is there | |
| Places for sessions, and for tokens | 250 each | None, they are given after the session or the token was looked up | All of them |
| Checking a password | One at a time | The turn of whoever is not signed in, with 10 tries a minute for each visitor. An IPv6 network of 64 bits is one visitor | A turn and tries for the signed-in |
| Memory for deliveries | 128 MB | A half for each inbox | The other half |
| Calls of a target | Four, or one in order | Those of the targets of the inbox | Those of all others |

A request is measured with everything that it takes in the file: method, path, event, head and body, and 4 KB for its rows.

A visitor is an IPv4 address or an IPv6 network of 64 bits, as the proxy reports it. Without a proxy that reports it, everybody is the same visitor.

These stay with strangers:

- Many addresses together. Each has a part of its own, so two of them fill the share of an inbox, and three on two inboxes all of the memory, when their bodies keep coming, at about 1.6 MB a second for an inbox. Then larger webhooks wait and are refused with 503. Those of up to 16 KB are not affected.
- New connections in such numbers that 2000 of them come before a small webhook is complete, which is 20,000 a second when the sender is 100 ms away. That needs a firewall in front.
- An inbox that checks no signature cannot tell its sender from anybody else who knows the address, so its rate can be used up.

## Constraints

Linux, macOS and Windows, on x86-64 and ARM64. The budgets are in [brief.md](brief.md#budgets), measured on a Linux worker of GitHub.

## Design tokens

`internal/web/static/tokens.css`.
