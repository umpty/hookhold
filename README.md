<img src=".github/logo.svg" width="72" height="72" alt="">

# hookhold

Self hosted inbox that keeps every webhook exactly as it came, forwards it with retries and replays it later.

Not released yet.

## Install and update

Linux and macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/umpty/install/main/install.sh | sh -s -- hookhold
```

Windows:

```powershell
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/umpty/install/main/install.ps1))) -Name hookhold
```

Run the same command again to update. With Homebrew: `brew install umpty/tap/hookhold` and `brew upgrade`.

## Usage

```sh
hookhold
```

## Development

```sh
make check
```

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

[MIT](LICENSE)
