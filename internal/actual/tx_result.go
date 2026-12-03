package actual

import "sure-sync/internal/domain"

// TxResult is the output of MapTransactions. Transactions are in export order,
// and each split parent is followed by its children.
type TxResult struct {
	Transactions []domain.Transaction
	Stats        TxStats
}

// TxStats counts what MapTransactions kept and dropped. TopLevel is the number
// of top-level rows in the export. TransferPairs counts each linked pair once.
type TxStats struct {
	TopLevel, SplitParents, Children, TransferPairs, UnpairedTransfers, TombstonesDropped, ExcludedRows, ZeroSkipped int
}
