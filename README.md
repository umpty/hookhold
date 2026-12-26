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

That is a complete Caddyfile. When strangers may know the address, this one stands more:

```
{
	servers {
		timeouts {
			read_body 10s
		}
	}
}

hooks.example.com {
	reverse_proxy 127.0.0.1:8080 {
		transport http {
			keepalive_idle_conns_per_host 1000
		}
	}
}
```

Caddy keeps 32 connections to hookhold open and makes a new one for everything beyond that. In a test with bursts of 1300 requests a second it ran out of local ports after some seconds and answered 502. With `keepalive_idle_conns_per_host` it did not. In another one, 1200 requests a second that never finished took 2 GB of memory from Caddy until it was killed, and `read_body` stopped that. It is also the time that a large webhook has to arrive, so give a slow sender more.

For nginx, inside the `server` block:

```nginx
location / {
	proxy_pass http://127.0.0.1:8080;
	proxy_http_version 1.1;
	proxy_set_header Connection "";
	proxy_set_header Host $host;
	proxy_set_header X-Forwarded-For $remote_addr;
	client_max_body_size 25m;
}
```

The line with `X-Forwarded-For` matters: hookhold counts wrong passwords for each visitor, and takes the last address there when the connection comes from this machine or a private network. Without the line a visitor could write any address there. nginx refuses bodies over 1 MB unless `client_max_body_size` says otherwise. When the public address has a port, write `$host:$server_port`.

The pages are behind the password at the same address. With `--admin-listen` they get a port of their own, and the public one serves nothing but webhooks.

### Forward to an application

Add a target to the inbox. It gets the same method, query and body, and the same headers with the same values. Some things about the headers are different:

- Names are written in the usual way, such as `X-Github-Event`, and in another order. Values of the same name keep theirs.
- What only concerns the way to hookhold is left out: `Host`, `Connection`, `Accept-Encoding`, `Via`, `Forwarded`, `X-Forwarded-*`, `X-Real-IP` and the like. The stored request has them.
- `Hookhold-Id` and `Hookhold-Attempt` are added, and `Hookhold-Replay: true` for a replay.

What to know:

- A status from 200 to 299 is a success. Anything else is tried again, 13 times over about two days, and then listed as failed until you replay it. A longer `Retry-After` is respected up to 12 hours.
- Every request arrives **at least once**. When the server dies between the answer of a target and the note of it, the request is sent again. `Hookhold-Id` is the same each time, so the target can tell.
- Up to four requests are on their way at once, and one that fails does not hold the others. With `Keep order` a target gets one at a time in the order of arrival, and one that fails holds the ones behind it.
- A sender that repeats an event is stored again and marked as a repeat, when the signature of the inbox is checked. `Skip repeats` leaves those out for a target that got the first one or still will. Once you delete a request, nothing knows its event any more, and a repeat of it is sent.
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

A new token ends the previous one at once. A token goes on working when the password changes, so make a new one when it may be known to somebody.

### Signatures

An inbox can check the signatures of Stripe, GitHub, Shopify, Slack and [Standard Webhooks](https://www.standardwebhooks.com), which Svix and others use. A request with a wrong signature is stored, answered with 401 and not forwarded. A replay judges the signature by the present settings. So after you correct a wrong secret, it sends what is real and leaves out what is forged, unless you tick that you want that too. Several secrets work at once while you replace one.

### What is kept, and what is refused

A sender gets its 200 after the request is flushed to the disk. A test kills the server again and again while 12 senders are busy, and another one fills the disk: every request that got a 200 is there afterwards, byte for byte.

- The head is kept as the bytes that came in, with the order and case of the headers. Behind a proxy that is what the proxy sent. Of a chunked body the content is kept, without the borders of the chunks and without trailers.
- Too large is 413, too many per second is 429, no room is 503, a wrong signature is 401. Each inbox counts what it refused, with the reason.
- Requests are deleted after 30 days, also those that never reached their target. Those are counted too, and named in the log. The age is measured by the time that passes and not by the clock, so a clock that is set wrong deletes nothing. While the server is switched off, at most one day counts.
- What strangers can take is limited for each inbox, and for each visitor there, so that whoever knows an address stops neither the others nor the real sender. [The table of shares](docs/architecture.md#shares) has every limit.
- Requests with a bad signature may take only a small part of the storage: for each inbox 1000 of them, or 64 MB, or a twentieth of all there is. They have a rate of their own. Beyond that they are still answered with 401, and only counted. The list of inboxes shows how many were not kept.
- An inbox that checks no signature may take a half of the storage, and all of those together three quarters. The rest is for webhooks with a valid signature.
- A body has 10 seconds to arrive, and one second more for each 32 KB that came, up to a minute. One of up to 16 KB needs no room of its own. Larger ones wait for up to 30 seconds when there is none, and one that stands still or is much too slow goes when others wait.
- You can delete requests: one, the ticked ones, or all that a filter finds.
- Everything but webhooks has to arrive within 10 seconds, and visitors who are not signed in have fewer places, apart from yours.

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
| `HOOKHOLD_RATE` | `--rate` | `50` | Webhooks per second for each inbox, ten times as many at once. Bad signatures are counted apart |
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

`hookhold password` ends every session. With another data directory than the usual one, both need `--data` or `HOOKHOLD_DATA`.

In the container the variable is set, and the file system is read only, so the backup goes through the standard output:

```sh
(umask 077 && docker compose exec -T hookhold /usr/local/bin/hookhold backup - > hookhold.db)
docker compose exec hookhold /usr/local/bin/hookhold password
```

A backup holds everything, also the signing secrets. `umask 077` keeps the file from other users of the machine. Check the exit code: when it is not 0, the backup is not complete.

To restore, stop the server, remove `hookhold.db`, `hookhold.db-wal` and `hookhold.db-shm` from the data directory, and put the backup there as `hookhold.db`. The user that runs the server has to own it. In the container:

```sh
docker compose stop
docker run --rm --interactive --user 65532 --volumes-from "$(docker compose ps --all --quiet hookhold)" busybox \
	sh -c 'cd /home/nonroot && rm -f hookhold.db hookhold.db-wal hookhold.db-shm && umask 077 && cat > hookhold.db' < hookhold.db
docker compose start
```

`hookhold help <command>` describes every option and the exit codes. `hookhold completion <shell>` prints a completion script.

`/healthz` says that the server runs, `/readyz` that it can store webhooks.

## Development

```sh
make check
```

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

[MIT](LICENSE)
