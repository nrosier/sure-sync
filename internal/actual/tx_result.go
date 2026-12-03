package actual

import "sure-sync/internal/domain"

// TxResult is the output of MapTransactions. Transactions are in export order,
// and each split parent is followed by its children.
type TxResult struct {
	Transactions []domain.Transaction
	Stats        TxStats
}

// TxStats counts what MapTransactions kept and dropped, so the output count can
// be reconciled by hand:
//
//	len(Transactions) = TopLevel - (top-level zeros) - TombstonesDropped - ExcludedRows + Children
//
// SplitParents, TransferPairs and UnpairedTransfers are informational and are
// not added or subtracted in that formula.
type TxStats struct {
	// TopLevel is the number of raw top-level export rows, including tombstoned
	// and excluded rows.
	TopLevel int
	// SplitParents is the number of top-level split parents that were kept. They
	// are already inside the TopLevel-based count, so they are not added or
	// subtracted. Informational only.
	SplitParents int
	// Children is the number of split children emitted as domain transactions,
	// each with ParentSourceID set. Zero-amount children are not counted here.
	Children int
	// TransferPairs is the number of distinct linked transfer pairs. Each pair is
	// two output rows, both already counted in the output total, so it is not
	// added to the output count. Informational only.
	TransferPairs int
	// UnpairedTransfers is the number of candidate transfer rows that were not
	// linked. They are emitted as ordinary rows and already counted. Informational
	// only.
	UnpairedTransfers int
	// TombstonesDropped is the number of tombstoned top-level rows dropped. It is
	// subtracted in the output formula.
	TombstonesDropped int
	// ExcludedRows is the number of top-level rows dropped by exclusion filters.
	// It is subtracted in the output formula.
	ExcludedRows int
	// ZeroSkipped is the number of zero-amount rows skipped. It counts both
	// top-level zeros and zero-amount children inside split parents, and there is
	// no separate field for child zeros. The output formula subtracts only the
	// top-level zeros, so the reconciliation is exact only when no child zeros
	// were skipped.
	ZeroSkipped int
}
