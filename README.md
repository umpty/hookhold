<img src=".github/logo.svg" width="72" height="72" alt="">

# hookhold

Self hosted inbox that keeps every webhook exactly as it came, forwards it with retries and replays it later.

Not released yet.

## Install and update

As a container, with this `compose.yaml`:

```yaml
services:
  hookhold:
    image: ghcr.io/umpty/hookhold:latest
    ports:
      - "127.0.0.1:8080:8080"
    environment:
      HOOKHOLD_URL: ${HOOKHOLD_URL:-http://127.0.0.1:8080}
    volumes:
      - data:/home/nonroot
    read_only: true
    cap_drop: [ALL]
    security_opt: [no-new-privileges:true]
    restart: unless-stopped
    healthcheck:
      test: [CMD, /usr/local/bin/hookhold, health]
      interval: 30s
      start_interval: 1s
      start_period: 30s
volumes:
  data:
```

```sh
docker compose up --detach
docker compose logs
docker compose pull && docker compose up --detach
```

The last line updates it.

As one binary for Linux and macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/umpty/install/main/install.sh | sh -s -- hookhold
```

For Windows:

```powershell
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/umpty/install/main/install.ps1))) -Name hookhold
```

Run the same command again to update. With Homebrew: `brew install umpty/tap/hookhold` and `brew upgrade`.

## Usage

```sh
hookhold serve
```

```
Choose a password at http://127.0.0.1:8080/setup
Setup code: M6TXU6WWOR5I
```

Open the address, make an inbox, and give its address to the sender. Every request to it shows up on the page at once, whatever its method and whatever path follows the address:

```sh
curl -d '{"hello":"world"}' http://127.0.0.1:8080/in/ghnbq4ysdjqz367qbozusxey5o/orders?page=2
```

To get webhooks from the internet, put a reverse proxy with a certificate in front, and tell hookhold its public address:

```sh
hookhold serve --url https://hooks.example.com
```

```
hooks.example.com {
	reverse_proxy 127.0.0.1:8080
}
```

That is a complete Caddyfile. The pages are behind the password at the same address. With `--admin-listen` they get a port of their own, and the public one serves nothing but webhooks.

### Forward to an application

Add a target to the inbox. It gets the method, the headers, the query and the body as they came.

- A status from 200 to 299 is a success. Anything else is tried again, 13 times over about two days, and then listed as failed until you replay it. A longer `Retry-After` is respected up to 12 hours.
- Every request arrives **at least once**. When the server dies between the answer of a target and the note of it, the request is sent again. `Hookhold-Id` is the same each time, so the target can tell. `Hookhold-Attempt` counts, and `Hookhold-Replay: true` marks a replay.
- Up to four requests are on their way at once, and one that fails does not hold the others. With `Keep order` a target gets one at a time in the order of arrival, and one that fails holds the ones behind it.
- A sender that repeats an event is stored again and marked as a repeat, when the signature of the inbox is checked. `Skip repeats` leaves those out for a target that got the first one or still will.
- Addresses in internal networks are refused unless the target allows them. The check looks at the address of the connection, so a name that changes makes no difference. Redirects are never followed. Link local addresses and the ones where clouds give out credentials are always refused.

### On your laptop

A target can also be a program that connects by itself, from behind any router. The page of the target makes a token and shows the command:

```sh
hookhold listen --server https://hooks.example.com http://localhost:3000/webhooks
```

```
hookhold: waiting for webhooks from https://hooks.example.com
22:14:07 POST /orders 200, 12 ms, attempt 1, pp47j5ddql6kvedm6wnvfpzlmp
```

What came in while it was not connected waits, and is passed on first. `--skip-waiting` leaves it out. A failed one is tried again like any other.

### Signatures

An inbox can check the signatures of Stripe, GitHub, Shopify, Slack and [Standard Webhooks](https://www.standardwebhooks.com), which Svix and others use. A request with a wrong signature is stored, answered with 401 and not forwarded. After you correct the secret, its page shows what the check says now, and you can replay it. Several secrets work at once while you replace one.

### What is kept, and what is refused

A sender gets its 200 after the request is flushed to the disk. A test kills the server again and again while 12 senders are busy, and another one fills the disk: every request that got a 200 is there afterwards, byte for byte.

- The head is kept as the bytes that came in, with the order and case of the headers. Behind a proxy that is what the proxy sent. Of a chunked body the content is kept, without the borders of the chunks and without trailers.
- Too large is 413, too many is 429, no room is 503, a wrong signature is 401. Each inbox counts what it refused, with the reason.
- Requests are deleted after 30 days, also those that never reached their target. Those are counted too.

## Configuration

Every option of `hookhold serve` is also a variable. An option wins.

| Variable | Option | Default | |
|---|---|---|---|
| `HOOKHOLD_LISTEN` | `--listen` | `127.0.0.1:8080` | Address and port. The container listens on `:8080` |
| `HOOKHOLD_URL` | `--url` | `http://127.0.0.1:8080` | Public address. The pages answer only under this name |
| `HOOKHOLD_ADMIN_LISTEN` | `--admin-listen` | | Serve the pages here, and only webhooks on the other address |
| `HOOKHOLD_ADMIN_URL` | `--admin-url` | | Address of the pages, when they have their own |
| `HOOKHOLD_DATA` | `--data` | `~/.local/share/hookhold` | Directory of the data. On macOS `~/Library/Application Support/hookhold`, on Windows `%LOCALAPPDATA%\hookhold` |
| `HOOKHOLD_MAX_BODY` | `--max-body` | `25M` | Largest body, up to 100M |
| `HOOKHOLD_RATE` | `--rate` | `50` | Webhooks per second for each inbox, ten times as many at once |
| `HOOKHOLD_KEEP` | `--keep` | `30d` | How long webhooks are kept |
| `HOOKHOLD_MAX_STORAGE` | `--max-storage` | `10G` | Refuse webhooks when the data is this large, 0 for no limit |
| `HOOKHOLD_MIN_FREE` | `--min-free` | `256M` | Refuse webhooks when the disk has less free than this |
| `HOOKHOLD_INSECURE_HTTP` | `--insecure-http` | `false` | Allow a public address without https |

`hookhold listen` reads `HOOKHOLD_SERVER`, and the token from `HOOKHOLD_TOKEN`, from `--token-file` or from the terminal.

### Backup and password

Both work while the server runs:

```sh
hookhold backup /srv/backup/hookhold.db
hookhold password
```

To restore, stop the server, remove `hookhold.db`, `hookhold.db-wal` and `hookhold.db-shm` from the data directory, and put the backup there as `hookhold.db`. A backup holds everything, also the signing secrets.

In the container the command goes behind `docker compose exec hookhold /usr/local/bin/hookhold`.

`hookhold help <command>` describes every option and the exit codes. `hookhold completion <shell>` prints a completion script.

`/healthz` says that the server runs, `/readyz` that it can store webhooks.

## Development

```sh
make check
```

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

[MIT](LICENSE)
