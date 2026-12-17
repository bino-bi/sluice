// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import "time"

// Test hooks.
var (
	ErrRebuildBusy = errRebuildBusy
	ErrRebuildRace = errRebuildRace
)

// SetRebuildSwapWait sets the lock wait of Rebuild and returns a restore.
func SetRebuildSwapWait(d time.Duration) func() {
	old := rebuildSwapWait
	rebuildSwapWait = d
	return func() { rebuildSwapWait = old }
}
