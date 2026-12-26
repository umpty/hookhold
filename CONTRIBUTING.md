# Contributing

This project follows the [umpty handbook](https://github.com/umpty/handbook). Read `process.md` there before the first change.

```sh
make check
```

runs the lint, tests and audit of CI. `make fmt` formats. A change is ready when `make check` passes.

## Requirements

- [Go](https://go.dev/dl/); the toolchain is pinned in `.go-version` and `make` fetches it
- make and `jq`
- A C compiler, which the race detector needs on Linux and Windows
- `make setup` installs the remaining tools into `.tools`

## Longer tests

`make extra` kills the server sixty times under load, measures the budgets of the [brief](docs/brief.md#budgets) and fuzzes the two places where bytes of strangers are parsed. With `HOOKHOLD_SMALL_DISK=<directory on a file system of 16 MB>` it also fills a disk. `make screens` opens every page in three browsers in a container. The workflow `extra` runs both on every pull request that changes the program.

`scripts/strangers.sh <commit>` starts the server of any commit in a container, attacks it, and prints how many webhooks of a normal sender next to it got a 200.

## Deviations

- `.github/dependabot.yml` is not managed, because it also moves the digest of the container image.
- The tests in `cmd/hookhold` import no package of the program. Go would not count what the built program covers.
