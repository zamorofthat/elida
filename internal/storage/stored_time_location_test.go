package storage

import (
	"testing"
	"time"
)

func TestStoredTimeLocationReadsBothStoredFormats(t *testing.T) {
	// stored start_time → its UTC offset in seconds, checked at that same
	// instant: a numeric offset may resolve to a DST-aware zone (the local one
	// when it matches), whose offset differs at other times of year.
	cases := map[string]int{
		"2026-12-06T00:22:42.261524-05:00":               -5 * 3600, // current driver, RFC3339
		"2026-12-06T05:22:42Z":                           0,
		"2026-03-15 10:30:00.123 -0400 EDT m=+12.000001": -4 * 3600, // legacy Time.String()
		"2026-03-15 10:30:00 +0530 IST":                  5*3600 + 1800,
	}
	for stored, want := range cases {
		at := time.Date(2026, 3, 15, 15, 0, 0, 0, time.UTC)
		if stored[:10] == "2026-12-06" {
			at = time.Date(2026, 12, 6, 5, 0, 0, 0, time.UTC)
		}
		if _, got := at.In(storedTimeLocation(stored)).Zone(); got != want {
			t.Errorf("storedTimeLocation(%q) offset = %d, want %d", stored, got, want)
		}
	}
}
