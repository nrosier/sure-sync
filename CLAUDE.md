# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## STATUS

Actual sync is built and merged. The Wealthfolio reader, mapping, matcher, and config are merged or in progress. The engine's Wealthfolio stage and the integration are not yet built. `SPEC.md` is the source of truth for design. Accounts are mapped, never created (B2). Implement in the order given in SPEC §8.

## COMMANDS

go.mod exists. Commands:

- Build the binary: `CGO_ENABLED=0 go build ./cmd/sure-sync` (the `modernc.org/sqlite` driver is pure Go and the binary must be static; no CGO, SPEC §2).
- Run all tests: `go test ./... -race` (cgo on, as CI runs it).
- Vet: `CGO_ENABLED=0 go vet ./...`
- Format check: `gofmt -l .` must print nothing.
- Run a single test: `go test -run '^TestName$' ./path/to/pkg`
- CLI flags: `--once`, `--dry-run`, `--full-resync`, `--config`.
- Subcommands: `sure-sync status`, `sure-sync accounts`.

## ARCHITECTURE

- **Data flow is one-way.** Actual Budget and Wealthfolio feed into Sure. Sure is a read-only downstream dashboard (SPEC §1).
- **Package responsibilities** (SPEC §6):
  - `cmd/sure-sync`: CLI flags, config loading, signal handling, scheduler loop.
  - `internal/config`: YAML and env config parsing and validation.
  - `internal/domain`: canonical normalized models (Account, Category, Tx, Trade).
  - `internal/actual`: reader interface, reader over the `tools/actual-helper` JSON output, and optional CLI/node wrapper for Actual Budget.
  - `internal/wealthfolio`: read-only MCP client for Wealthfolio `/mcp` (read tools allowlisted).
  - `internal/sure`: HTTP client with retry and auth, DTOs, and domain-to-DTO mapping.
  - `internal/state`: `sync_state.db` repository and SHA-256 hashing.
  - `internal/syncer`: ordered reconciliation, dry-run diffing, and metrics.
- **Reconciliation order** (SPEC §5): accounts, categories, tags, Actual transactions, then Wealthfolio activities. Later steps depend on IDs produced by earlier ones.
- **Four-case algorithm** (SPEC §5): A create, B skip, C update, D delete. Each case is keyed on the `sync_entities` table in `sync_state.db`.
- **Why the local state DB exists:** Sure dedupes transactions on POST via `external_id`, but PATCH/DELETE need Sure's UUID and trades have no external ID, so `sync_state.db` holds update and delete targets and trade dedup (SPEC §5).

## INVARIANTS

- Use `decimal.Decimal` (`github.com/shopspring/decimal`) for all money, shares, prices, and fees. Never `float64` (SPEC §2).
- Actual amounts are integer cents. Convert with `decimal.New(amount, -2)` (SPEC §3.1).
- Sources are read-only: Actual through the API helper (never sync or writes), Wealthfolio through MCP with a read-only token and an allowlist of read tools (SPEC §7.3, S3). Sure-sync never writes to either source (user rule).
- Never call a Wealthfolio tool that is not on the read allowlist (SPEC §3.2).
- Sign convention: Actual amount `< 0` maps to `expense` with `abs(amount)`; `> 0` maps to `income` (SPEC §4.3).
- Trades must not send `category_id` (SPEC §4.4, item 1).
- Transfers must not be double-counted as income and expense; the Sure representation is an open item (SPEC §4.3).
- `exclude_accounts` and `exclude_categories` are honored (SPEC §7.4).
- `--dry-run` must not mutate Sure or `sync_state.db` (SPEC §7.1).
- Withholding tax is a categorized expense transaction. Dividends and interest are trade types (SPEC §4.4).
- Standalone fees are trade type `fee`, not categorized transactions (SPEC §4.4 item 4).
- Bodies are wrapped: {"transaction": {...}} and {"trade": {...}} (SPEC §4, R1).
- Dividend trades use a positive `amount`, which the UI shows as an inflow. Never infer direction from the API's returned `amount` (SPEC §4.4 item 2).
- Wealthfolio DIVIDEND amount is net; the Sure dividend trade uses gross = amount + tax, and tax is a separate Investment Taxes expense (SPEC §4.4 item 2).
- Actual dates are plain YYYY-MM-DD, and split children come from the parent's `subtransactions` array (SPEC §3.1).
- Wealthfolio result rows use camelCase keys, and paging is 1-based (SPEC §3.2).
- Actual transfers are two-way links in different accounts with opposite amounts; one Sure transfer per pair, never two independent rows (SPEC §3.1, §4.3).
- Starting balance is a reconciliation valuation at the start date; the balance is the latest valuation plus later non-excluded transactions (SPEC §4.1).
- Investment-to-bank transfers are one deposit or withdrawal trade with transfer_account_id (SPEC §4.3).
- Bank-to-bank transfers need both legs, each with transfer_account_id pointing at the other; a single leg records no link (SPEC §4.3).
- Transfer pairs sync as one unit via sync_pairs (SPEC §5, E1). For bank-to-bank, delete or update both Sure legs together; deleting one leaves an unlinked double-counted transaction (SPEC §4.3, §5).
- Wealthfolio DEPOSIT and WITHDRAWAL map to native deposit and withdrawal trades on the investment account (SPEC §4.4 item 5).
- Every transaction and trade sends an explicit `currency`; sure-sync never converts and never relies on Sure's default (SPEC §4.5).
- Accounts are never created by sure-sync; they must be mapped in account_map to an existing Sure account (SPEC §4.1, B2).
- `actual_currency` is an override over the budget default currency (`getPreferences`); a missing value with no default is an error (SPEC §3.1).
- start_date is required and is the anchor date; starting balances come from the full export, not the API. history_start_date (default start_date) governs which transactions and activities sync and never changes the anchor (SPEC §4.1, §7.7, E2, E3).
- Wealthfolio symbols go to Sure as ticker (not manual_ticker); transfers sync only as matched two-leg pairs (SPEC §3.2, W2, W3).
- Only POSTED Wealthfolio activities sync; interest and dividends use gross (amount + tax) (SPEC §3.2, §4.4, WF-D4, WF-D5).

## OPEN ITEMS

Sure's OpenAPI spec (`/docs/api/openapi.yaml`) lives in the Sure project, not this repo, and is the authority for payload shapes. The items below are open. Check each item against that spec before implementing the related code:

Pending transfer: not seen to become confirmed within 37 seconds (SPEC §4.3).

Sure's reports: how USD balances convert to the family currency; not tested (SPEC §4.5).

Wealthfolio accounts: create one Sure investment account per Wealthfolio account in the UI and map each in wealthfolio_account_map (W1).

Wealthfolio USD account mapping is still to be chosen for the 42 USD activities (SPEC §4.5).

## TESTING

Required unit and integration test scope is defined in SPEC §7.6. Follow that section rather than inferring scope from this file.
