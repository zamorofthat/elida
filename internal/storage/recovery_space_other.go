//go:build !linux && !darwin && !windows

package storage

// Platforms without a volume probe still enforce the SQLite page budget.
func (q *recoveryQueue) hasSpace() bool { return true }
