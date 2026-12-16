package calculation

import (
	"context"
	"time"
)

// InputValueMapSQL lets the external tests explain LoadInputValueMap's plan.
const InputValueMapSQL = inputValueMapSQL

// SetCopyRowsAt makes result sets of n rows or more go through COPY, until
// the returned func restores the default.
func SetCopyRowsAt(n int) (restore func()) {
	old := copyRowsAt
	copyRowsAt = n
	return func() { copyRowsAt = old }
}

// SetLeanCellsAt makes metrics of n cells or more take the lean path,
// until the returned func restores the default.
func SetLeanCellsAt(n int64) (restore func()) {
	old := leanCellsAt
	leanCellsAt = n
	return func() { leanCellsAt = old }
}

// HoldPassLock takes revisionID's pass lock in the database as another
// gateway's pass would, until release is called.
func HoldPassLock(s *Store, revisionID string) (release func(), err error) {
	l, err := s.lockPasses(context.Background(), revisionID)
	if err != nil {
		return nil, err
	}
	return l.release, nil
}

// SetPassLockPing checks held pass locks every d, until the returned func
// restores the default.
func SetPassLockPing(d time.Duration) (restore func()) {
	old := passLockPing
	passLockPing = d
	return func() { passLockPing = old }
}

// RunUnderPassLock runs pass as a recalculation pass holds its lock.
func RunUnderPassLock(s *Scheduler, revisionID string, pass func(context.Context) error) error {
	return s.underPassLock(context.Background(), revisionID, pass)
}

// SetHeldMinCells keeps metrics of n cells or more across passes, until the
// returned func restores the default.
func SetHeldMinCells(n int64) (restore func()) {
	old := heldMinCells.Swap(n)
	return func() { heldMinCells.Store(old) }
}

// SetHeldTimes sets how long a kept copy is served and how often copies are
// renewed, until the returned func restores the defaults.
func SetHeldTimes(maxAge, renewEvery time.Duration) (restore func()) {
	oldAge, oldEvery := heldMaxAge.Swap(int64(maxAge)), heldRenewEvery.Swap(int64(renewEvery))
	return func() { heldMaxAge.Store(oldAge); heldRenewEvery.Store(oldEvery) }
}

// RenewHeldNow runs one round of the kept copies' renewal.
func RenewHeldNow() { renewHeldNow() }

// HeldCopy is metricID's kept copy as s would serve it now (up to date), or
// nil.
func HeldCopy(s *Scheduler, modelID, revisionID, metricID string) map[string]float64 {
	return s.earlierPassValues(context.Background(), modelID, revisionID, metricID, true)
}
