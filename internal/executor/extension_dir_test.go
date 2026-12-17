// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import (
	"context"
	"path/filepath"
	"testing"
)

// The directory is set at open time, so it is in place before the attach
// hook LOADs an extension. The name has characters that a DSN must escape.
func TestNewSetsExtensionDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ext dir&x=1")
	ctx := context.Background()
	e, err := New(ctx, Config{Harden: HardenConfig{ExtensionDirectory: dir}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = e.Close() }()

	var got string
	row := e.DB().QueryRowContext(ctx, "SELECT current_setting('extension_directory')")
	if err := row.Scan(&got); err != nil {
		t.Fatalf("read extension_directory: %v", err)
	}
	if got != dir {
		t.Fatalf("extension_directory = %q; want %q", got, dir)
	}
}
