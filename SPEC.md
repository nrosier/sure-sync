# Project Specification: `sure-sync` (Actual Budget & Wealthfolio → Sure Sync Daemon)

## 1. Overview & Goal
Build a standalone, idempotent, crash-safe synchronization daemon in **Go** (`sure-sync`) that reads financial data from **Actual Budget** and **Wealthfolio** (the canonical sources of truth) and pushes all accounts, categories, tags, transactions (including splits and transfers), investment trades, fees, dividends, and taxes into a self-hosted **Sure** (`we-promise/sure`) instance via its REST API (`v1`).

Sure acts strictly as a read-only consolidated net-worth and reporting dashboard; data flows strictly **one-way**:
- `Actual Budget` → `Sure` (Banking, cashflow, categories, tags, splits, transfers)
- `Wealthfolio` → `Sure` (Investment accounts, buy/sell trades with execution fees, dividends, interest, withholding taxes/TOB, standalone custody fees, and deposits/withdrawals)

---

## 2. Tech Stack & Constraints
- **Language:** Go 1.23+
- **Financial Math:** Use `github.com/shopspring/decimal` exclusively for all monetary quantities, share counts, unit prices, and fees. Never use `float64` for financial amounts.
- **SQLite Driver:** Use pure-Go `modernc.org/sqlite` (no CGO) so the binary cross-compiles cleanly to static Linux/macOS binaries and minimal `scratch` / `distroless` Docker images.
- **Configuration:** Support environment variables and/or a YAML config file (`config.yaml`), plus CLI flags (`--once`, `--dry-run`, `--full-resync`, `--config`).
- **Scheduling:** Support both one-shot execution (`--once` for cron/systemd) and built-in daemon mode (`SYNC_INTERVAL`, e.g., `1h` or cron expression).
- **Logging:** Structured JSON or clean human-readable logging using standard library `log/slog`.
- **Node helper:** `tools/actual-helper/` uses `@actual-app/api` (Node 20.12+) for Actual reads. It is the only Node component.

---

## 3. Data Sources & Ingestion Strategy

### 3.1 Actual Budget Reader
Actual Budget is read through the official `@actual-app/api` Node client, which downloads the budget into a local cache and reads it. The helper lives in `tools/actual-helper/` and is read-only: it calls only `init`, `downloadBudget`, `shutdown`, `getAccounts`, `getCategoryGroups`, `getCategories`, `getPayees`, `getTransactions`, and `getPreferences` (read-only), and never calls `sync` or a write function (S1, S3). Dates are plain `YYYY-MM-DD`. Time-suffixed strings are rejected. The end date is optional (omitting it returns all rows). Verified against a live budget.
- **Accounts (`getAccounts`):** `id`, `name`, `offbudget`, `closed`, `tombstone`.
- Currency (user decision): the budget default is read with `getPreferences()` as `defaultCurrencyCode` (verified: EUR). The per-account `actual_currency` in config is an override for an account whose currency differs from the default. A missing override uses the default. There is no hard-coded currency in code.
- **Categories (`getCategoryGroups` & `getCategories`):** 2-level hierarchy (`Category Group` → `Category`), filtering `tombstone = 0`.
- **Transactions (`getTransactions`):**
  - Filter out deleted rows (`tombstone = 1`). The API returned no tombstoned rows in the test budget; the filter is kept (not exercised).
  - Handle **Split Transactions**: Split parents are rows with `is_parent` set (verified, 25 in the test budget). Child lines are nested in the parent's `subtransactions` array and are NOT returned as top-level rows (verified: 0 top-level children). Read children from `subtransactions`, not by joining on parent_id.
  - Handle **Transfers**: Transfers are rows with `transfer_id` set (verified: 62 rows). No `transferred_id` key exists on rows. Verified: transfers are two-way links. Each side's `transfer_id` holds the other side's id, and the two sides are in different accounts with opposite amounts and the same date (31 pairs in the test budget). Use the pair to create one Sure transfer or to mark both sides, not two independent income and expense rows (SPEC §4.3).
  - Parse `#tags` from transaction `notes`.
  - Convert Actual's integer cents (e.g., `-7550` = `-75.50`) using `decimal.New(amount, -2)`. Verified: amounts arrive as integers (S4). Verified: all 1445 amounts are integers.

Actual Budget stores amounts in the budget currency; each account's currency is read from the API (to-verify whether Actual exposes a per-account currency).

### 3.2 Wealthfolio Reader
Read through Wealthfolio's MCP server at `WF_MCP_URL` (Streamable HTTP, `/mcp`) using a read-only personal access token (`WF_MCP_TOKEN`). Only read tools are called. The client allowlists read tools by name, because the server also exposes write-capable tools such as `prepare_budget_change` and `create_categorization_rule` (S2, S3). Live-verified: initialize returns 200 and a session id (S4). The `app.db` direct read is dropped. The activity read is `search_activities` (read-only per its `readOnlyHint` annotation). It takes camelCase optional arguments `accountId`, `activityType`, `dateFrom`, `dateTo`, `symbol`, `query`, `needsReview`, `page`, and `pageSize`. Paging is 1-based (page 1 returns rows). Page size is clamped to 200 on the server (verified). Page 0 is valid but returns the same rows as page 1. The result is `structuredContent.activities` with `totalRowCount` and `totalPages`. Decision: the sync pages through all results (page 1 to `totalPages`, with `pageSize` set as high as the server allows; the server's maximum is 200 (verified)).
- **Income summary (`get_income`):** The Wealthfolio `get_income` tool returns totalIncome and a byType breakdown (verified, F5). It is read-only and optional for sync.
- **Accounts (`accounts`):** `id`, `name`, `currency`, `account_type`, `is_active`.
- **Assets / Securities (`assets`):** `id`, `symbol`, `name`, `asset_type`, `currency` (map Yahoo-compatible symbols like `TICK.A`, `TICK.B`).
- **Activities (`search_activities`):** Verified field names on result rows are camelCase: `date` (ISO-8601 with offset), `activityType`, `amount`, `quantity`, `unitPrice`, `fee`, `currency`, `accountId`, `notes`, `status`. Note that the spec's `activity_date`, `unit_price`, and `account_id` map to `date`, `unitPrice`, and `accountId` on rows. `comment` is not a row key; `notes` is. The field names below are the database names and are mapped to the result rows. Withholding tax is in the `tax` field on DIVIDEND and INTEREST rows; `fee` is set on BUY and SELL rows (verified: 5 DIVIDEND and 4 INTEREST rows carry tax, 8 BUY and 1 SELL carry fee). This instance has no standalone TAX or FEE activities.
  - `BUY` / `SELL`: `id`, `account_id`, `asset_id`, `activity_date`, `quantity`, `unit_price`, `fee`, `currency`, `notes`.
  - `DIVIDEND` / `INTEREST`: `id`, `account_id`, `asset_id`, `activity_date`, `amount` (or `quantity * unit_price`), `fee`, `currency`, `notes`. DIVIDEND `amount` is NET of withholding tax; gross = amount + tax (verified on a real row; synthetic example: 31.25 + 6.50 = 37.75).
  - `TAX` (Withholding tax / Belgian TOB): `id`, `account_id`, `asset_id`, `activity_date`, `fee` / `amount`, `currency`, `notes`.
  - `FEE` (Standalone account/custody fees): `id`, `account_id`, `activity_date`, `fee` / `amount`, `currency`, `notes`.
  - `DEPOSIT` / `WITHDRAWAL` / `TRANSFER_IN` / `TRANSFER_OUT`: `id`, `account_id`, `activity_date`, `amount`, `currency`, `notes`.
  - DEPOSIT and WITHDRAWAL rows have no `symbol` (verified on all rows), so they map to cash flows, not to a security (F4).

Each activity's `currency` field is authoritative for its amount (verified: 42 USD, 11 EUR, all matching their account). Only POSTED activities sync (WF-D5); the other statuses are counted as skipped.

**Decisions (Wealthfolio, all user-approved):**
- **W1 Accounts (user-approved):** each Wealthfolio account maps to its own new Sure investment account, created by the user in Sure's UI. sure-sync never creates accounts. There are three Wealthfolio accounts (two EUR, one USD). Mapping is by `wealthfolio_account_map` in `config.yaml`, as for Actual's `account_map`.
- **W2 Tickers (user-approved):** a Wealthfolio symbol (for example `TICK.A` or `TICK.B`) is sent to Sure as the trade's `ticker` field, so Sure resolves the security. `manual_ticker` is not used. Test trades on the playground created unnamed securities, so names may need filling in Sure afterwards.
- **W3 Transfers (user-approved):** a `TRANSFER_IN` or `TRANSFER_OUT` is matched to its Actual bank side by the same amount (opposite sign), a date within 2 days, and the matching account pair. A matched pair syncs as one Sure transfer through the bank-to-bank rule in §4.3 (two linked legs). An unmatched Wealthfolio transfer is reported by count and not synced.
- **W4 Withholding tax (user-approved):** the Wealthfolio `tax` field on `DIVIDEND` and `INTEREST` rows (verified). Dividend trades use the gross amount (`amount` + `tax`); the tax is a separate Investment Taxes expense (§4.4 item 2).
- **W5 Currency (user-approved):** each Wealthfolio row keeps its own `currency` field. sure-sync sends it explicitly and never converts (verified: Sure stores USD as USD).
- **WF-D1 Transfer map (user-approved):** a new config key `wealthfolio_transfer_map` maps each Wealthfolio account id to the Actual account id that is its bank side. A Wealthfolio transfer matches only its paired Actual account.
- **WF-D2 Changed trades (user-approved):** Sure has no PATCH for trades in the client, so a changed Wealthfolio trade is deleted and recreated, counted as one update, and the stored id is replaced.
- **WF-D3 Investment Taxes (user-approved):** the category is looked up by name in Sure and created if missing. The name is configurable as `investment_tax_category`, default "Investment Taxes".
- **WF-D4 Interest (user-approved):** `INTEREST` rows get the same gross-plus-tax rule as dividends: a trade with amount = amount + tax, and tax as a separate Investment Taxes expense. Four verified `INTEREST` rows carry tax.
- **WF-D5 Status (user-approved):** only `POSTED` activities sync. `PENDING`, `DRAFT`, and `VOID` are counted as skipped and never written to Sure.

Config keys for Wealthfolio: wealthfolio_account_map, wealthfolio_transfer_map, investment_tax_category (default "Investment Taxes").

---

## 4. Target API: Sure REST API (`v1`) Mapping Rules

Authenticate all requests against `SURE_BASE_URL` with the `X-Api-Key: <SURE_API_KEY>` header (F1). Reference Sure's OpenAPI spec (`/docs/api/openapi.yaml`) for exact payload schemas.

### 4.1 Accounts
- Map Actual Budget accounts and Wealthfolio accounts to Sure accounts via explicit config mapping only: `account_map` for Actual and `wealthfolio_account_map` for Wealthfolio, both in `config.yaml`. The user creates Sure accounts in the UI first; sure-sync never calls `POST /api/v1/accounts`, which does not exist in Sure's v1 API (D4). Accounts are never auto-created: Sure's API cannot create them (B2). Every Actual account that syncs needs a mapping in account_map to an existing Sure account. Unmapped accounts are reported and skipped.
- **Important:** Starting balances (D2): create one reconciliation valuation per account at the chosen start date, set to the Actual balance on that date (POST /api/v1/valuations). Transactions and POSTED Wealthfolio activities sync from `history_start_date` (optional, default `start_date`, must be on or before it). With the default, only rows after `start_date` sync; with an earlier `history_start_date`, every row dated on or after it syncs as history, including rows on or before `start_date`. The anchor stays at `start_date`, and its amount is always the balance over every transaction on or before `start_date`, including rows before `history_start_date`, so the export reads the full Actual history. Sure has no API to set an opening balance, and the balance equals the latest valuation plus later non-excluded transactions (verified on the playground, one account). Valuations are created once and PATCHed when the start date or balance changes; they are never deleted (E5). Every PATCH is logged at info level with the short account id and the old and new amounts; moving start_date moves the valuation date in place with the same log line (the old date is not stored, so it is not compared). Two date sets apply to Actual rows. The mapped set is every row dated on or after `history_start_date`, inclusive (with the default this includes `start_date` itself); it decides transfer linkage and whether a stored pair is gone. The sync window is narrower by default: rows strictly after `start_date`, or on or after an earlier `history_start_date`; it decides what syncs. Boundary rules: (1) A stored standard row or split parent outside the sync window (for example re-dated to on or before `start_date`) is deleted from Sure (case D), because the anchor now counts it. (2) A transfer pair stays linked while both legs are in the mapped set; it syncs only when both legs are in the sync window, and a pair with a leg dated exactly on `start_date` (default config) is skipped but never deleted by the pair path. (3) A pair is removed only when fewer than two linked legs remain in the mapped set, that is, a leg moved before `history_start_date` (or before `start_date` by default) or was removed. The remaining in-window leg syncs as a standard row first; its POST reuses `external_id` `actual:<id>`, so Sure dedupes it to that leg's existing pair record and the standard row's state holds that Sure id. Before any delete, the pair path reads the Sure ids claimed by live standard rows (`sync_entities`, entity `transaction`, not deleted). A Sure leg still claimed by a live standard row is kept, and state points at it. The other Sure leg is deleted. If that claim read fails, nothing is deleted and one item error is counted. (4) A Wealthfolio transfer is matched in two passes. Pass 1 runs only for transfers whose own date is in the sync window, against Actual rows in the sync window; only pass 1 creates or updates a pair, and only when both legs are in the window. Pass 2 runs for every transfer still unmatched (including transfers outside the window), against the mapped-set rows pass 1 did not take (for example one dated on `start_date`). A pass-2 match creates and updates nothing: it only keeps an existing pair whose stored bank leg is that same Actual row. Any other stored pair without a pass-1 match is removed as in rule (3). Wealthfolio rows are filtered per stage instead: a Wealthfolio row outside the window is not synced, and a stored Wealthfolio record whose row leaves the window is kept, not deleted.

### 4.2 Categories & Tags (Actual Budget → Sure)
- **Categories (`GET /api/v1/categories`, `POST /api/v1/categories`):**
  - First sync Actual's `category_groups` as top-level Sure categories (`parent_id: null`).
  - Next sync Actual's `categories` as child Sure categories (`parent_id: <sure_group_id>`).
  - Deduplicate by name if a matching category already exists in Sure before creating.
- **Tags (`GET /api/v1/tags`, `POST /api/v1/tags`):**
  - Extract `#tag` tokens from Actual transaction notes, resolve existing Sure tags by case-insensitive name, or create new ones, and attach `tag_ids` to the Sure transaction.
- Categories and tags: renames and removals are logged, not synced (E4).

### 4.3 Transactions, Splits & Transfers (Actual Budget → Sure)
- **Sign & Nature Convention:**
  - Actual amount `< 0` (outflow) → Sure `amount: abs(amount)`, `nature: "expense"`.
  - Actual amount `> 0` (inflow) → Sure `amount: amount`, `nature: "income"`.
  - Actual amount `== 0` → Skip unless it is a parent split transaction whose children sum to non-zero.
- **Standard Transactions (`POST /api/v1/transactions`, `PATCH /api/v1/transactions/{id}`, `DELETE /api/v1/transactions/{id}`):**
  - Map `date`, `amount`, `nature`, `name` (payee name), `notes`, `category_id`, `tag_ids`, and `account_id`.
- **Split Transactions (`POST /api/v1/transactions/{id}/split`):**
  - Create the parent transaction first with the total net amount.
  - Call `/api/v1/transactions/{sure_parent_id}/split` passing the child splits (`amount`, `category_id`, `notes`).
  - Track parent and child split state so edits to any child line item trigger an update/re-split cleanly.
- **Transfers:**
  - Investment-to-bank transfer (D3): create one deposit or withdrawal trade on the investment account with `transfer_account_id` (POST /api/v1/trades). Sure links both sides. Do not send two independent categorized transactions. A single transaction with `transfer_account_id` on POST /api/v1/transactions records no link. A linked pair (both legs, each pointing at the other) does (verified). `transfer_account_id` on POST /api/v1/transactions must be used on BOTH legs of a bank-to-bank pair, and never on a single leg.
  - Bank-to-bank transfer (verified): create BOTH legs as transactions, each with `transfer_account_id` set to the other account (outflow with nature `expense`, inflow with nature `income`). Sure links them into one transfer (GET /api/v1/transfers). A single leg records no link. Deleting only one leg removes the transfer record and leaves the other leg as an unlinked standard transaction, which double-counts (verified). The sync must therefore delete and update the two legs as one unit, keyed by the pair in sync_state.db. The transfer status observed was `pending`; it stayed `pending` for at least 37 seconds, and whether it reaches `confirmed` is still untested after 37 seconds.
  - If only one side is in a synced account (e.g., transfer to an external un-synced account), treat it as a standard `income` or `expense`.

### 4.4 Investments, Trades, Fees, Dividends & Taxes (Wealthfolio → Sure)
Mapping rules for Wealthfolio are in the decisions W1 to W5 in §3.2; this section gives the per-activity Sure request shapes.

Map Wealthfolio activities into Sure's polymorphic investment ledger:

1. **`BUY` / `SELL` → `POST /api/v1/trades`:** Trades that change are deleted and recreated, since Sure has no trade PATCH in the client (WF-D2).
   - Fields: `account_id`, `date`, `ticker` (or `manual_ticker` if asset is unlisted/custom), `qty` (positive `qty`; a sell is `type: "sell"`). Probed: a positive qty is accepted for sell and stored negative (R5). `price` (`unit_price`), `currency`, `fee` (execution commission), `notes`. Trade `notes` is accepted but returned null (R4); do not depend on it.
   - **Gotcha:** Do **not** send `category_id` on `POST /api/v1/trades` (Sure's trade endpoint rejects or errors on category IDs).
2. **`DIVIDEND` / `INTEREST` → `POST /api/v1/trades`:**
   - Use `type: "dividend"` or `type: "interest"` on `POST /api/v1/trades` instead of a categorized transaction (D3). INTEREST follows the same gross-plus-tax rule as DIVIDEND (WF-D4). Do not send `category_id`; trade POST does not accept it, so these are not mapped to a category.
   - Withholding tax (D1): record the tax as a categorized expense transaction in Investment Taxes on the same account. The dividend trade carries the gross amount, computed as Wealthfolio `amount` + `tax` (verified; synthetic example: net 31.25 + tax 6.50 = gross 37.75), so the gross trade and the tax expense reconcile to the net cash received.
   - Withholding tax on a dividend or interest row is read from `tax > 0`, not `fee > 0`. Verified on the playground: a positive `amount` on a `dividend` trade shows as a green inflow in the Sure UI, and the account balance rose by the same amount. The API read-back returned `amount` -1.23 for that trade, so the response sign must not be used to infer direction.
3. **`TAX` (Withholding Tax / TOB) → `POST /api/v1/transactions`:** The Investment Taxes category is created in Sure when missing (WF-D3).
   - Record as a cash outflow on the investment account: `nature: "expense"`, `amount: abs(tax_amount)`, `category_id` mapped to a configurable `"Investment Taxes"` category (D2), and descriptive `notes` (e.g., `"Withholding Tax - TICK.B"` or `"TOB - TICK.A"`).
   - Verified (R3): `POST /api/v1/transactions` accepts this on an investment account with no `category_id`.
4. **`FEE` (Account / Custody Fee) → `POST /api/v1/transactions`:**
   - Standalone account or custody fees not attached to a trade go as trade type `fee` via `POST /api/v1/trades`, with a positive `amount` and no `category_id`. This was accepted on the playground and stored as +0.10 (R-fee).
5. **`DEPOSIT` / `WITHDRAWAL` → `POST /api/v1/transactions`:**
   - Record with `kind: "investment_contribution"` (or link as a transfer if matched with an Actual Budget bank transfer) so Sure separates capital inflows from portfolio returns.
   - `kind` is read-only in responses and cannot be set on write. Decision: map DEPOSIT and WITHDRAWAL to Sure's native `deposit` and `withdrawal` trade types via POST /api/v1/trades on the investment account (user-approved). Sure stores them as transactions. No category, and no security, since Wealthfolio rows have no symbol.

### 4.5 Currency

sure-sync keeps every record in its own currency (user decision). Each transaction and trade is sent with its `currency` field set to the source currency, so Wealthfolio USD activities are stored as USD in Sure.

Sure does not convert and records no exchange rate for these writes (verified, 2026-12-03). Balances and totals in Sure therefore mix currencies unless each currency is kept in its own account.

Actual account currency comes from config (§3.1); Wealthfolio's currency comes from each activity (§3.2).

The sync must always send `currency` explicitly. Do not rely on Sure's default, which the probe could not confirm (the default was EUR on EUR accounts; the account-versus-family question is untested).

Balance-sheet totals convert to the family currency on read (spec: GET /api/v1/balance_sheet). That conversion is Sure's, not sure-sync's.

Open: how Sure converts USD balances in reports; not tested.

- Open (B3): the production Sure account for the 42 Wealthfolio USD activities is not chosen. Options considered: a new USD investment account, or a EUR account holding USD records. The playground's Account A account was changed to USD for testing (B3, B5).

---

## 5. Idempotency & State Management (`sync_state.db`)

Sure dedupes transactions on POST via `external_id`, but PATCH/DELETE need Sure's UUID and trades have no external ID. So `sure-sync` must keep its own local SQLite state database (`STATE_DB_PATH`, default `./data/sync_state.db`) for update and delete targets and trade dedup. Probed (R2): a replayed `external_id` returns the original record and does not update fields.

### Schema
```sql
CREATE TABLE IF NOT EXISTS sync_entities (
    source TEXT NOT NULL,              -- 'actual' | 'wealthfolio'
    entity_type TEXT NOT NULL,         -- 'account' | 'category' | 'tag' | 'transaction' | 'trade'
    source_id TEXT NOT NULL,           -- UUID/ID from Actual or Wealthfolio
    sure_id TEXT NOT NULL,             -- Returned ID from Sure API
    payload_hash TEXT NOT NULL,        -- SHA-256 of canonical normalized payload
    is_deleted INTEGER NOT NULL DEFAULT 0,
    last_synced_at DATETIME NOT NULL,
    PRIMARY KEY (source, entity_type, source_id)
);

CREATE TABLE IF NOT EXISTS sync_runs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    started_at DATETIME NOT NULL,
    finished_at DATETIME,
    status TEXT NOT NULL,              -- 'running' | 'success' | 'partial_error' | 'failed'
    created_count INTEGER DEFAULT 0,
    updated_count INTEGER DEFAULT 0,
    deleted_count INTEGER DEFAULT 0,
    error_message TEXT
);

CREATE TABLE IF NOT EXISTS sync_pairs (
    source TEXT,                       -- 'actual' | 'wealthfolio'
    pair_id TEXT,                      -- Pair key (one bank-to-bank transfer)
    leg_a_source_id TEXT,              -- Source ID of leg A
    leg_b_source_id TEXT,              -- Source ID of leg B
    sure_id_a TEXT,                    -- Sure transaction ID of leg A
    sure_id_b TEXT,                    -- Sure transaction ID of leg B
    payload_hash TEXT,                 -- SHA-256 of canonical normalized pair payload
    is_deleted INTEGER DEFAULT 0,
    last_synced_at DATETIME,
    PRIMARY KEY (source, pair_id)
);

```

### Sync Reconciliation Algorithm (Executed in Strict Dependency Order)

1. **Accounts** (Actual + Wealthfolio)
2. **Categories** (Actual groups first, then child categories; plus default investment categories for Dividends, Taxes, Fees)
3. **Tags** (Extracted from Actual notes)
4. **Actual Budget Transactions** (Standard transactions first, then split parents + child splits, then transfer linking)
5. **Wealthfolio Activities** (Chronological order by `activity_date` so buys precede sells for accurate cost basis in Sure)

For each item:

* Compute deterministic `payload_hash` (SHA-256 over canonical JSON of all mapped fields).
* **Case A — Not in `sync_entities`:** Call `POST` on Sure API → insert row into `sync_entities`.
* **Case B — Exists in `sync_entities`, `is_deleted = 0`, hash unchanged:** Skip (no API call).
* **Case C — Exists in `sync_entities`, `is_deleted = 0`, hash changed:** Call `PATCH`/`PUT` on Sure API → update `payload_hash` and `last_synced_at`.
* **Case D — Marked `tombstone = 1` or removed from source (`is_deleted = 0` locally):** Call `DELETE` on Sure API → set `is_deleted = 1` in `sync_entities`.

A bank-to-bank transfer is one unit. `sync_state.db` must store the pair so that a change or deletion of either leg updates or deletes both Sure legs together (SPEC §4.3, verified one-leg deletion). A bank-to-bank transfer pair is one unit in sync_pairs: create, update, and delete both legs together (verified: one-leg deletion leaves an unlinked double-count).

---

## 6. Project Directory Structure

```text
sure-sync/
├── cmd/
│   └── sure-sync/
│       └── main.go                 # CLI flags, subcommands (run, status, accounts), config loader, signal handling, scheduler loop
├── internal/
│   ├── config/
│   │   └── config.go               # YAML + Env config parsing & validation
│   ├── domain/
│   │   └── models.go               # Canonical normalized domain models (Account, Category, Tx, Trade)
│   ├── actual/
│   │   ├── reader.go               # Interface for Actual Budget data source
│   │   ├── helper_reader.go        # Reads Actual via tools/actual-helper JSON output
│   │   └── cli_reader.go           # Optional wrapper around @actual-app/cli / node script
│   ├── wealthfolio/
│   │   └── mcp_reader.go           # Read-only MCP client for Wealthfolio /mcp (read tools allowlisted)
│   ├── sure/
│   │   ├── client.go               # HTTP client with retries, rate-limit backoff (429), auth
│   │   ├── types.go                # Sure REST API request/response DTOs
│   │   └── mapper.go               # Domain -> Sure DTO mapping (sign flips, split logic, trade mapping)
│   ├── state/
│   │   └── store.go                # SQLite sync_state.db repository & SHA-256 hashing
│   └── syncer/
│       └── engine.go               # Orchestrates ordered reconciliation, dry-run diffing, metrics
├── config.example.yaml
├── Dockerfile                      # Multi-stage build -> distroless/static non-root image
├── go.mod
└── README.md

```

---

## 7. Non-Functional Requirements & Edge Cases

1. **Dry-Run Mode (`--dry-run`):** Executes full source reads, normalization, and hash diffs against `sync_state.db`, logging every `CREATE`, `UPDATE`, and `DELETE` operation that *would* occur without mutating Sure or `sync_state.db`.
2. **Rate Limiting & Retries:** Implement exponential backoff on HTTP `429` and `5xx` responses from Sure, with configurable request pacing (`RATE_LIMIT_RPS`, default `5` req/s) so bulk historical imports (10,000+ transactions) don't overwhelm the Sure Ruby/Rails server.
3. **Database Locking Safety:** Neither source database is opened directly. Actual is read through its API client and Wealthfolio through its MCP server, both read-only (S1, S2).
4. **Account & Category Allow/Deny Lists:** Support `exclude_accounts` and `exclude_categories` in `config.yaml` (e.g., to prevent double-counting if an investment account is tracked in both Actual as an off-budget balance and in Wealthfolio with full trades).
5. **Reconciliation Summary & Post-Sync Hook:** At the end of each run, log counts (`created`, `updated`, `deleted`, `skipped`, `errors`) and optionally trigger Sure's household balance recalculation endpoint if new historical backdated entries were inserted.
6. **Testing:**
* Unit tests for sign inversion, split transaction assembly, tag extraction, SHA-256 determinism, and Wealthfolio `BUY`/`SELL`/`DIVIDEND`/`TAX`/`FEE` mapping.
* Integration tests using an in-memory SQLite fixture for Actual & Wealthfolio paired with an `httptest.Server` mock of Sure's `v1` API verifying full idempotency across two consecutive runs.
7. **Start date and balances (E2, E3):** `start_date` is required (`YYYY-MM-DD`; first build: 2026-12-01). It is the anchor date only. Each account's starting balance is computed from the full export (signed amounts of non-tombstoned top-level parent rows dated on or before `start_date`, before exclusion filters) and cross-checked once against Actual's `getAccountBalance` (read-only). The helper is run without a start filter so that every earlier row counts. `history_start_date` (optional, default `start_date`, on or before it) governs which transactions and POSTED Wealthfolio activities sync (§4.1); it never changes the anchor date or amount. A changed anchor amount is PATCHed in place (case C) and logged at info level with the short account id and the old and new amounts. The §3.1 helper read allowlist does not change.
   Environment overrides for dates: `START_DATE` (`start_date`) and `HISTORY_START_DATE` (`history_start_date`), both `YYYY-MM-DD`.

---

## 8. Implementation Milestones for the Coding Agent

First build scope (B1): Actual Budget only (Milestones 1, 2, and 4, plus the CLI in 5). Wealthfolio (Milestone 3) follows after the USD account question is settled. Commit each milestone to main separately (B4).

1. **Milestone 1 — Scaffolding & State Store:** Set up Go module, `config.go`, `domain/models.go`, and `state/store.go` (`sync_state.db` schema + SHA-256 hash helpers).
2. **Milestone 2 — Sure API Client:** Implement `internal/sure/client.go` and `types.go` covering accounts, categories, tags, transactions, splits, and trades, with retry/backoff and `--dry-run` wrapper.
3. **Milestone 3 — Wealthfolio Reader & Sync:** Implement the Wealthfolio MCP reader (`wealthfolio/mcp_reader.go`) and mapping for `BUY`, `SELL`, `DIVIDEND`, `INTEREST`, `TAX`, `FEE`, and `DEPOSIT`/`WITHDRAWAL`.
   Milestone 3 is now approved to build after the Sure account decision (W1).
4. **Milestone 4 — Actual Budget Reader & Sync:** Implement the Actual reader over the Node helper (`actual/cli_reader.go` or equivalent) (categories, tags, transactions, splits, transfers) and integrate into `syncer/engine.go`.
5. **Milestone 5 — CLI, Scheduler, Docker & Tests:** Wire up `--once`, `--dry-run`, daemon loop, `status` and `accounts` subcommands (D5), `Dockerfile`, `config.example.yaml`, and end-to-end idempotency tests.

Engine (next milestone): eight tasks, T1 to T9, per the engine plan (pair table, read-only store, client gaps, start-date config, mapper, engine core, categories and valuations, transactions, splits and pairs, final review).
