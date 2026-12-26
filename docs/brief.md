# Brief

| Field | Value |
|---|---|
| Size | application |
| Blueprint | [service.md](https://github.com/umpty/handbook/blob/main/blueprints/service.md) and [web-app.md](https://github.com/umpty/handbook/blob/main/blueprints/web-app.md) |
| Stack | go |
| Owner | ssl |

## Problem

A webhook is sent once, at a moment the receiver does not choose. When the application is down, being deployed or wrong at that moment, the event is gone, or comes back hours later when the sender retries at all. Afterwards nobody can say what exactly arrived, because the framework has already parsed it, and a signature can no longer be checked. Services that solve this keep payment and customer data on a computer of someone else, and the ones to host yourself ask for a database server and a queue.

## Users

Developers and administrators with one to some dozens of integrations (payments, code hosting, shops, chat) and one small server. They can start a binary or a container and put a reverse proxy in front of it. Also a developer who wants the webhooks of a public address on a laptop.

## Prior art

The tools that were used ran in a container and got the same awkward request: header names in mixed case, one name twice, an encoded slash in the path, a body with a repeated JSON key, an invalid UTF-8 byte and a zero byte. Then a target that answers with a redirect to an internal address, a restart, and a disk of 3 MB.

| Tool | Used or read | Gets right | Gets wrong | We take |
|---|---|---|---|---|
| whook, July 2026 | Used | One Go binary with SQLite, stores before it answers, retries, a dead letter list, five signature schemes. On a full disk it answers 500 | Only `POST` and no path below the address: 404. Order and case of header names and the `Host` are lost. The body in its interface is damaged where it is not UTF-8. Follows a redirect of a target into the internal network, with the payload, and reaches internal addresses without asking. No login by default, and the token of the page goes into its address. No live view, no replay of many, no connection to a laptop | Storing before answering, one binary |
| webhook-tester 2 | Used | Clear live page. Keeps the body byte for byte, and any method and path | Everything is gone after a restart. Two headers with one name become one line joined by a semicolon. No forwarding from the server, no signatures, no login | The live page |
| gosmee | Help and manual read, its image started | A client that forwards to a program on a laptop, over an outgoing connection | A relay: what arrives while no client is connected is not kept. No page to look back | The outgoing connection |
| Convoy | Read | The most complete gateway: many tenants, filters, circuit breaker | Needs PostgreSQL and Redis. Elastic License, some functions need a key | Retries in large numbers |
| Hookdeck | Read | The best at tracing one event through retries, a good command for the laptop | Hosted only, paid beyond a small volume, payloads leave the house | Replay of a filtered set |
| Svix Play, webhook.site, smee | Read | An address in one click | Hosted, for testing only, addresses open to whoever knows them. smee keeps nothing | An address in one click |

## What makes this one worth using

1. **What was answered with success is on the disk**, also after `kill -9` and with a full disk, and both are shown by tests that anyone can run. What was refused is counted and shown, with the reason.
2. **It keeps the request itself**: the head as the bytes that came in, with order, case and repeated names, and the body byte for byte. A signature can still be checked a month later.
3. **It cannot be used to reach the internal network by accident.** The address is checked at the moment of connecting, redirects are never followed, and the addresses of cloud metadata cannot be allowed at all.
4. It is one binary of one process with one file, with a login from the first start, and it reaches a program on a laptop or behind a home router with a queue that waits for it.

## Stack

Go: a network service that ships as one binary, with plain request and response work ([stack.md](https://github.com/umpty/handbook/blob/main/stack.md), step 3). SQLite without cgo as the store. Rust was ruled out because nothing here is bound by latency or memory, and its HTTP server does not hand out the original head either.

## Scope

- Inboxes: an address that cannot be guessed, any method, any path below it.
- A live list, search, the request as text, as formatted JSON or as bytes, and as a download.
- Signatures of Stripe, GitHub, Shopify, Slack and Standard Webhooks, with more than one secret while one is being replaced.
- Forwarding to several targets, with retries, in parallel or in order.
- Replay of one, of a selection, or of everything a filter finds.
- A target that is a program elsewhere, which connects by itself with `hookhold listen`.
- Limits on size, rate, age and storage. Backup with one command.

## Non goals

- Sending webhooks to customers. That is what Convoy and Svix are for.
- Changing a payload on its way, or filters on its content.
- More than one user, roles, a cluster, a database server.
- TLS certificates. A reverse proxy does that.
- Notifications by mail or chat.
- An interface for programs besides the connection of `hookhold listen`.

## Updates

The installer, Homebrew or the container image, from the table in [updates.md](https://github.com/umpty/handbook/blob/main/updates.md). One SQLite file holds everything. It records the version of its format. On start a newer program makes a copy and migrates. An older program refuses a file that is newer than itself.

## Budgets

Measured by `make extra` on a Linux worker of GitHub, with the data on its disk. Every pull request that changes the program measures them again.

| Budget | Target | Measured by |
|---|---|---|
| Answer to a webhook of 2 KB, 50 senders at once, 99th percentile | under 100 ms | `make extra` |
| Webhooks of 2 KB stored per second, 50 senders at once | at least 500 | `make extra` |
| Resident memory with 100,000 stored requests, under that load | under 150 MB | `make extra` |
| First page of the list with 100,000 stored requests, 99th percentile | under 100 ms | `make extra` |
| Start with 100,000 stored requests until ready | under 500 ms | `make extra` |

## Entry points

In [architecture.md](architecture.md#threats).

## Deviations

- **No OpenAPI document and no public interface for programs.** The only machine interface is the connection between `hookhold listen` and the server, both ours, described in `docs/architecture.md`.
- **No manual page.** The help of each command is complete.
- **No metrics endpoint.** One small server for one owner. The page shows what waits, what failed and what was refused.
- **Plain JavaScript in one file and HTML from the server**, no second stack. The script only keeps a page fresh and copies an address, and every page works without it.
- **No rollback without a schema change.** The copy that is made before a migration is the way back, because one process owns the file and two versions never run side by side.

## Done

- A sender that got a success finds its request, byte for byte, after `kill -9` at any moment. A test kills the server again and again under load.
- With a full disk every request is refused with 503, nothing that was stored is lost, and it goes on by itself when there is space.
- A target name that changes its address, a redirect and every spelling of an internal address end in a refused connection, shown by tests that fail without the check.
- The signatures agree with the examples of the providers and with their own libraries.
- Every page works in WebKit and Chromium at 390, 1024 and 1440 px, light and dark, with the keyboard, with no finding of the accessibility check.
- A target gets each request at least once, and with the order option in the order of arrival.
- The container of the README starts with a read only file system and without rights, and keeps its data over an update.
