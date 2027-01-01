package pgtest

import (
	_ "embed"
	"testing"
)

//go:embed suite_counting.sql
var suiteCounting string

// SuiteCounting gives the database the platform's shared counting functions, which in a real environment the
// platform's own migrations make.
func (d *DB) SuiteCounting(t *testing.T) {
	t.Helper()
	if err := d.Exec(t.Context(), suiteCounting); err != nil {
		t.Fatalf("suite counting: %v", err)
	}
}
