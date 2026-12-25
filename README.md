<img src=".github/logo.svg" width="72" height="72" alt="">

# hookhold

Self hosted inbox that keeps every webhook exactly as it came, forwards it with retries and replays it later.

Not released yet.

## Usage

```sh
hookhold serve
```

It prints an address and a code. Open the address, enter the code and choose a password. Then make an inbox and give its address to the sender. `hookhold serve --help` lists the settings.

## Development

```sh
make check
```

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

[MIT](LICENSE)
