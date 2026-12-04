<p align="center">
  <a href="https://github.com/nrosier/sure-sync/actions/workflows/docker.yml"><img alt="Docker" src="https://github.com/nrosier/sure-sync/actions/workflows/docker.yml/badge.svg"></a>
  <a href="https://github.com/nrosier/sure-sync/releases"><img alt="Version" src="https://img.shields.io/github/v/release/nrosier/sure-sync"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/github/license/nrosier/sure-sync"></a>
</p>

# sure-sync

sure-sync is a standalone, idempotent sync daemon. It reads Actual Budget and Wealthfolio and pushes accounts, categories, transactions, splits, transfers, and trades into a self-hosted Sure instance over its REST API.

## Status

The first build covers Actual Budget only (Milestones 1, 2, 4 and the CLI with `--once` and `--dry-run`).

Not built yet:

- Wealthfolio sync (Milestone 3)
- The daemon loop
- Docker-compose
- `--full-resync`

## How it works

- Sync is one-way.
- Actual is read through its `@actual-app/api` helper in `tools/actual-helper`. The helper is read-only.
- Sure is written through its REST v1 API.
- A local `sync_state.db` keeps the idempotency state.
- Sure accounts must already exist and be mapped in `account_map`. sure-sync never creates accounts.

## Usage

Build the binary:

```sh
CGO_ENABLED=0 go build ./cmd/sure-sync
```

Copy `config.example.yaml` to `config.yaml`, then run a dry run. Dry-run writes nothing:

```sh
./sure-sync --config config.yaml --once --dry-run
```

Credentials come from environment variables, never from the repo.

## Development

```sh
go vet ./...
go test ./... -race   # cgo on
gofmt -l .            # must print nothing
```

## Security

The repo ignores `.env` and `config.yaml`. Report security issues privately by opening a GitHub security advisory on this repo.

## License

MIT. See [LICENSE](LICENSE).
