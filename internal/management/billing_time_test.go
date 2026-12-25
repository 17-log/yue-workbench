package management

import (
	"net/url"
	"testing"
	"time"
)

func TestBillingBoundariesAcrossTimeZones(t *testing.T) {
	la, err := loadBillingLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	utc := time.Date(2026, 12, 1, 7, 30, 0, 0, time.UTC)
	start, end := billingPeriod(utc, la)
	if billingMonth(utc, la) != "2026-11" || start.UTC().Format(time.RFC3339) != "2026-11-01T07:00:00Z" ||
		end.UTC().Format(time.RFC3339) != "2026-12-01T08:00:00Z" || billingMonth(end, la) != "2026-12" {
		t.Fatalf("unexpected Los Angeles boundaries %s – %s", start, end)
	}
	for _, tc := range []struct{ zone, day, start, end string }{
		{"America/Sao_Paulo", "2018-11-04", "2018-11-04T03:00:00Z", "2018-11-05T02:00:00Z"},
		{"America/Havana", "2025-11-02", "2025-11-02T04:00:00Z", "2025-11-03T05:00:00Z"},
	} {
		t.Run(tc.zone, func(t *testing.T) {
			zone, err := loadBillingLocation(tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			q := url.Values{"start_date": {tc.day}, "end_date": {tc.day}}
			first, firstErr := usageTimeInput(q, "start", zone)
			last, lastErr := usageTimeInput(q, "end", zone)
			if firstErr != nil || lastErr != nil || first != tc.start || last != tc.end {
				t.Fatalf("date %s: got %s – %s (%v, %v)", tc.day, first, last, firstErr, lastErr)
			}
		})
	}
}
