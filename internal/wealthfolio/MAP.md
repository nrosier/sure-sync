# internal/wealthfolio

Read-only reader for Wealthfolio. It fetches activities over the MCP server at `/mcp` (Streamable HTTP) and maps them toward Sure (SPEC §3.2, §4.4).

## Files

- `mcp_client.go`: MCP client (`New`, `SearchActivities`); handshake, session reuse, paging, and the tool allowlist.
- `mcp_client_test.go`: fake MCP server tests for paging, handshake order, allowlist, SSE, error redaction, and decimals.
- `activity.go`: `Activity` type and `UnmarshalJSON` (camelCase rows, decimals with no float).
- `map.go`: in progress. Activity-to-Sure mapping (BUY, SELL, DIVIDEND, INTEREST, TAX, FEE, DEPOSIT, WITHDRAWAL).
- `match.go`: in progress. Wealthfolio transfer to Actual bank-leg matcher (W3, WF-D1).

## Read-only rule

- Never write to Wealthfolio.
- Tool allowlist: `search_activities` only (`allowedTools` in `mcp_client.go`). `callTool` rejects any other name before sending a request.

## Rules

- WF-D1: `wealthfolio_transfer_map` pairs each Wealthfolio account with its Actual bank account.
- WF-D2: a changed trade is deleted and recreated; the stored id is replaced.
- WF-D3: `investment_tax_category` (default "Investment Taxes") is looked up by name and created if missing.
- WF-D4: INTEREST uses gross (amount + tax) and tax is a separate expense, as for DIVIDEND.
- WF-D5: only POSTED activities sync; PENDING, DRAFT, and VOID are counted as skipped.

## Not built yet

- Integration test (in-memory SQLite plus `httptest` Sure mock, two runs).

## Built

- Engine stage for Wealthfolio in `internal/syncer/engine.go`, and binary wiring in `cmd/sure-sync` (the reader is built only when `wealthfolio_account_map` is set).
