package syncer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"sure-sync/internal/actual"
	"sure-sync/internal/domain"
	"sure-sync/internal/state"
	"sure-sync/internal/sure"
	"sure-sync/internal/wealthfolio"
)

// WFReader reads activities from Wealthfolio. *wealthfolio.Client satisfies
// it. Implementations must never write to Wealthfolio.
type WFReader interface {
	SearchActivities(ctx context.Context) ([]wealthfolio.Activity, error)
}

// CategoryResolver finds a Sure category id by name in Sure's category list. It
// is a pure lookup: it never creates a category. found is false when no
// category has the name.
type CategoryResolver func(name string, list []sure.Category) (id string, found bool)

// Reader reads a budget export from Actual Budget. *actual.HelperReader
// satisfies it. Implementations must never write to Actual Budget.
type Reader interface {
	ReadBudget(ctx context.Context) (actual.Export, error)
}

// Sure is the subset of the Sure client the stages need. *sure.Client
// satisfies it (checked in engine_test.go). A dry-run client records writes
// instead of sending them.
type Sure interface {
	Accounts(ctx context.Context) ([]sure.Account, error)
	Categories(ctx context.Context) ([]sure.Category, error)
	Tags(ctx context.Context) ([]sure.Tag, error)
	CreateCategory(ctx context.Context, req sure.CategoryRequest) (*sure.Category, error)
	CreateTag(ctx context.Context, req sure.TagRequest) (*sure.Tag, error)
	CreateTransaction(ctx context.Context, req sure.TransactionRequest) (*sure.Transaction, error)
	UpdateTransaction(ctx context.Context, id string, req sure.TransactionRequest) (*sure.Transaction, error)
	DeleteTransaction(ctx context.Context, id string) error
	CreateValuation(ctx context.Context, req sure.ValuationRequest) (*sure.Valuation, error)
	UpdateValuation(ctx context.Context, id string, req sure.ValuationRequest) (sure.Valuation, error)
	CreateTrade(ctx context.Context, req sure.TradeRequest) (*sure.Trade, error)
	DeleteTrade(ctx context.Context, id string) error
	CreateSplit(ctx context.Context, parentID string, lines []sure.SplitLine) ([]sure.Transaction, error)
	UpdateSplit(ctx context.Context, parentID string, lines []sure.SplitLine) (sure.Split, error)
	DeleteSplit(ctx context.Context, parentID string) error
}

// Store is the subset of the sync_state.db repository the stages need.
// *state.Store satisfies it. In dry-run the caller passes a read-only store;
// the engine never calls a write method on it in dry-run.
type Store interface {
	GetEntity(source, entityType, sourceID string) (state.Entity, bool, error)
	UpsertEntity(e state.Entity) error
	MarkDeleted(source, entityType, sourceID string, syncedAt time.Time) error
	ListEntities(source, entityType string, includeDeleted bool) ([]state.Entity, error)
	StartRun(startedAt time.Time) (int64, error)
	FinishRun(id int64, status string, counts state.Counts, errorMessage string) error
	GetPair(source, pairID string) (state.Pair, bool, error)
	UpsertPair(p state.Pair) error
	MarkPairDeleted(source, pairID string) error
	ListPairs(source string, includeDeleted bool) ([]state.Pair, error)
}

// Deps holds the engine's collaborators and its Actual-to-Sure configuration.
type Deps struct {
	Reader Reader
	Sure   Sure
	Store  Store

	// AccountMap maps an Actual account id to a Sure account UUID.
	AccountMap map[string]string
	// ActualCurrency maps an Actual account id to a currency override.
	ActualCurrency map[string]string
	// ExcludeAccounts and ExcludeCategories are matched against Actual ids
	// or names (SPEC §7.4).
	ExcludeAccounts   []string
	ExcludeCategories []string
	// StartDate is the anchor date, YYYY-MM-DD: each account's starting
	// valuation is dated here and set to the Actual balance on this day (SPEC
	// §4.1, §7.7).
	StartDate string
	// HistoryStartDate is the first day whose transactions and Wealthfolio
	// activities sync, YYYY-MM-DD. Empty selects StartDate. It never changes
	// the anchor date or amount. See inSyncWindow.
	HistoryStartDate string

	// WFReader reads Wealthfolio activities. A nil WFReader disables the
	// Wealthfolio stage.
	WFReader WFReader
	// WFAccountMap maps a Wealthfolio account id to a Sure account UUID (W1).
	WFAccountMap map[string]string
	// WFTransferMap maps a Wealthfolio account id to the Actual account id that
	// is its bank side (WF-D1).
	WFTransferMap map[string]string
	// InvestmentTaxCategory is the Sure category name for tax expenses (WF-D3).
	// Empty selects "Investment Taxes".
	InvestmentTaxCategory string
	// CategoryResolver looks up the tax category by name. Nil selects a
	// case-insensitive name match on a top-level category.
	CategoryResolver CategoryResolver

	// BackupDir is where Run writes a state backup before any Sure write. Empty
	// disables the backup. It is never written in dry-run. The Store must
	// implement Backuper when BackupDir is set.
	BackupDir string
	// BackupKeep is the number of backups to keep. Zero or less selects 14.
	BackupKeep int
}

// defaultBackupKeep is used when Deps.BackupKeep is not set.
const defaultBackupKeep = 14

// Backuper writes a consistent copy of the state store. *state.Store satisfies
// it.
type Backuper interface {
	Backup(dir string, keep int, now time.Time) (string, error)
}

// Engine runs one reconciliation pass.
type Engine struct {
	deps   Deps
	stages []stage
}

// stage is one reconciliation step. A non-nil error return is fatal and fails
// the run. Item errors are counted with runState.itemError and do not stop it.
type stage struct {
	name string
	run  func(ctx context.Context, rs *runState) error
}

// New builds an Engine with the documented stage order (SPEC §5).
func New(deps Deps) *Engine {
	return &Engine{deps: deps, stages: defaultStages()}
}

// defaultStages lists the stages in the order they run. Bodies are filled by
// later tasks; until then each stage is a no-op.
func defaultStages() []stage {
	return []stage{
		{name: "categories", run: syncCategories},
		{name: "tags", run: syncTags},
		{name: "valuations", run: syncValuations},
		{name: "transactions", run: syncStandardTransactions},
		// engine-T8 fills split parents and transfer pairs.
		{name: "split_parents", run: syncSplitParents},
		{name: "transfer_pairs", run: syncTransferPairs},
		{name: "wealthfolio", run: syncWealthfolioActivities},
		{name: "deletions", run: noopStage},
	}
}

func noopStage(context.Context, *runState) error { return nil }

// runState holds everything one Run passes to its stages.
type runState struct {
	dryRun bool
	deps   Deps

	export       actual.Export
	accounts     []domain.Account
	categories   []domain.Category
	transactions []domain.Transaction
	txStats      actual.TxStats

	// sureAccounts, sureCategories and sureTags are the Sure lists read at the
	// start of the run.
	sureAccounts   []sure.Account
	sureCategories []sure.Category
	sureTags       []sure.Tag

	// resolver maps source ids to Sure ids for the mapper.
	resolver sure.Resolver
	// skippedAccounts holds Actual account ids with no AccountMap entry.
	skippedAccounts map[string]bool

	// wf holds the Wealthfolio rows read, mapped, and matched before the stages.
	wf wfState

	sum Summary
}

// writeOK reports whether a stage may write to Sure or the store. Every write
// a stage makes must be guarded by it.
func (rs *runState) writeOK() bool {
	return !rs.dryRun
}

// itemError counts one item-level failure. The run continues.
func (rs *runState) itemError() {
	rs.sum.Errors++
}

// accountSkipped reports whether rows of the Actual account are skipped in
// later stages because the account has no mapping.
func (rs *runState) accountSkipped(actualAccountID string) bool {
	return rs.skippedAccounts[actualAccountID]
}

// Run executes the stages in order and returns the summary. A read, mapping,
// or stage-fatal error returns a non-nil error and status failed. Item errors
// leave the run partial_error. In dryRun no write reaches Sure or the store.
func (e *Engine) Run(ctx context.Context, dryRun bool) (Summary, error) {
	rs := &runState{
		dryRun:          dryRun,
		deps:            e.deps,
		skippedAccounts: map[string]bool{},
		sum:             Summary{DryRun: dryRun},
	}

	if rs.writeOK() && e.deps.BackupDir != "" {
		if err := e.backup(); err != nil {
			rs.sum.Status = StatusFailed
			return rs.sum, fmt.Errorf("backup: %w", err)
		}
	}

	var runID int64
	if rs.writeOK() {
		id, err := e.deps.Store.StartRun(time.Now().UTC())
		if err != nil {
			rs.sum.Status = StatusFailed
			return rs.sum, fmt.Errorf("start run: %w", err)
		}
		runID = id
	}

	export, err := e.deps.Reader.ReadBudget(ctx)
	if err != nil {
		return e.fail(rs, runID, "read budget", err)
	}
	rs.export = export

	if e.deps.WFReader != nil {
		rows, err := e.deps.WFReader.SearchActivities(ctx)
		if err != nil {
			return e.fail(rs, runID, "read wealthfolio", err)
		}
		rs.wf.enabled = true
		rs.wf.rows = rows
	}

	if err := e.mapDomain(rs); err != nil {
		return e.fail(rs, runID, "map", err)
	}
	if err := e.resolveAccounts(ctx, rs); err != nil {
		return e.fail(rs, runID, "resolve accounts", err)
	}
	if err := prepareWealthfolio(rs); err != nil {
		return e.fail(rs, runID, "map wealthfolio", err)
	}

	for _, st := range e.stages {
		if err := st.run(ctx, rs); err != nil {
			return e.fail(rs, runID, st.name, err)
		}
	}

	rs.sum.Status = StatusSuccess
	if rs.sum.Errors > 0 {
		rs.sum.Status = StatusPartialError
	}
	if err := e.finishRun(rs, runID, rs.sum.Status, ""); err != nil {
		return rs.sum, err
	}
	return rs.sum, nil
}

// backup writes one state backup. A store that cannot back up is an error, so
// no write happens without a backup.
func (e *Engine) backup() error {
	b, ok := e.deps.Store.(Backuper)
	if !ok {
		return errors.New("state store cannot back up")
	}
	keep := e.deps.BackupKeep
	if keep < 1 {
		keep = defaultBackupKeep
	}
	_, err := b.Backup(e.deps.BackupDir, keep, time.Now().UTC())
	return err
}

// fail marks the run failed, records it when writes are allowed, and returns
// the summary with a wrapped error. The message names the phase only.
func (e *Engine) fail(rs *runState, runID int64, phase string, err error) (Summary, error) {
	rs.sum.Status = StatusFailed
	wrapped := fmt.Errorf("%s: %w", phase, err)
	if ferr := e.finishRun(rs, runID, StatusFailed, phase+" failed"); ferr != nil {
		return rs.sum, fmt.Errorf("%w; finish run: %v", wrapped, ferr)
	}
	return rs.sum, wrapped
}

// finishRun writes the final status and counts. It is a no-op in dry-run.
func (e *Engine) finishRun(rs *runState, runID int64, status, msg string) error {
	if !rs.writeOK() {
		return nil
	}
	counts := state.Counts{
		Created: int64(rs.sum.Created),
		Updated: int64(rs.sum.Updated),
		Deleted: int64(rs.sum.Deleted),
	}
	return e.deps.Store.FinishRun(runID, status, counts, msg)
}

// mapDomain converts the export into domain rows. Errors are fatal.
func (e *Engine) mapDomain(rs *runState) error {
	f := actual.Filters{
		ExcludeAccounts:   e.deps.ExcludeAccounts,
		ExcludeCategories: e.deps.ExcludeCategories,
	}
	accounts, err := actual.MapAccounts(rs.export, f, e.deps.ActualCurrency)
	if err != nil {
		return err
	}
	categories, err := actual.MapCategories(rs.export, f)
	if err != nil {
		return err
	}
	// Only rows dated on or after the history start become domain rows: the
	// same rows the export held when it started at that date. The full export
	// stays in rs.export for the starting balance (valuation.go), which sums
	// every row on or before StartDate. This set decides transfer linkage and
	// which stored pairs are gone, so a leg dated on StartDate still links and
	// is never deleted by the pair path. Which rows sync is decided per stage
	// by inSyncWindow, which also leaves out StartDate itself by default.
	txs, err := actual.MapTransactions(mappedExport(rs), f)
	if err != nil {
		return err
	}
	rs.accounts = accounts
	rs.categories = categories
	rs.transactions = txs.Transactions
	rs.txStats = txs.Stats
	return nil
}

// mappedExport returns rs.export with only the top-level rows dated on or
// after the history start, inclusive (split children stay with their parent).
// This is what the helper exported when it was run from that date. A row whose
// date is not a valid YYYY-MM-DD is kept, so MapTransactions still rejects it.
func mappedExport(rs *runState) actual.Export {
	from := rs.historyStart()
	out := rs.export
	out.Transactions = make([]actual.Transaction, 0, len(rs.export.Transactions))
	for _, tx := range rs.export.Transactions {
		if _, err := time.Parse(isoDate, tx.Date); err != nil || tx.Date >= from {
			out.Transactions = append(out.Transactions, tx)
		}
	}
	return out
}

// resolveAccounts reads the Sure lists, then resolves each mapped Actual
// account. An unmapped account is counted as skipped. A mapping to a Sure id
// that is not in the Sure list is fatal. Reads run in dry-run too.
func (e *Engine) resolveAccounts(ctx context.Context, rs *runState) error {
	sureAccounts, err := e.deps.Sure.Accounts(ctx)
	if err != nil {
		return fmt.Errorf("list sure accounts: %w", err)
	}
	sureTags, err := e.deps.Sure.Tags(ctx)
	if err != nil {
		return fmt.Errorf("list sure tags: %w", err)
	}
	sureCategories, err := e.deps.Sure.Categories(ctx)
	if err != nil {
		return fmt.Errorf("list sure categories: %w", err)
	}
	rs.sureAccounts = sureAccounts
	rs.sureCategories = sureCategories
	rs.sureTags = sureTags

	known := make(map[string]bool, len(sureAccounts))
	for _, a := range sureAccounts {
		known[a.ID] = true
	}
	rs.resolver = sure.Resolver{
		Accounts:   map[string]string{},
		Categories: map[string]string{},
		Tags:       make(map[string]string, len(sureTags)),
	}
	for _, t := range sureTags {
		rs.resolver.Tags[strings.ToLower(t.Name)] = t.ID
	}

	for i, a := range rs.accounts {
		sureID, ok := e.deps.AccountMap[a.SourceID]
		if !ok || sureID == "" {
			rs.skippedAccounts[a.SourceID] = true
			rs.sum.Skipped++
			continue
		}
		if !known[sureID] {
			return fmt.Errorf("mapped account at index %d is not in the sure account list", i)
		}
		rs.resolver.Accounts[a.SourceID] = sureID
	}
	return nil
}
