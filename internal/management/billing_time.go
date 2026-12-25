package management

import (
	"net/url"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
)

const budgetZone = "Asia/Shanghai"

var billingLocations sync.Map

func loadBillingLocation(name string) (*time.Location, error) {
	if len(name) > 64 || name == "Local" || strings.HasPrefix(name, "/") || strings.Contains(name, "..") || strings.HasPrefix(name, "right/") || strings.HasPrefix(name, "posix/") {
		return nil, invalid
	}
	if cached, ok := billingLocations.Load(name); ok {
		return cached.(*time.Location), nil
	}
	zone, err := time.LoadLocation(name)
	if err != nil || name == "" {
		return nil, invalid
	}
	cached, _ := billingLocations.LoadOrStore(name, zone)
	return cached.(*time.Location), nil
}

func (i Identity) billingLocation() *time.Location {
	if i.billingZone != nil {
		return i.billingZone
	}
	zone, _ := loadBillingLocation(budgetZone)
	return zone
}

// billingBoundary takes a civil date encoded in UTC and finds its first instant
// in zone, including days with a missing or repeated local midnight.
func billingBoundary(date time.Time, zone *time.Location) time.Time {
	for local := date.Add(-36 * time.Hour).In(zone); ; {
		_, offset := local.Zone()
		_, next := local.ZoneBounds()
		wall := date.Add(-time.Duration(offset) * time.Second).In(zone)
		if wall.Before(local) {
			wall = local
		}
		if next.IsZero() || wall.Before(next) {
			return wall
		}
		local = next.In(zone)
	}
}

func monthBoundary(year int, month time.Month, zone *time.Location) time.Time {
	return billingBoundary(time.Date(year, month, 1, 0, 0, 0, 0, time.UTC), zone)
}

func billingPeriod(now time.Time, zone *time.Location) (time.Time, time.Time) {
	local := now.In(zone)
	return monthBoundary(local.Year(), local.Month(), zone), monthBoundary(local.Year(), local.Month()+1, zone)
}

func billingMonth(now time.Time, zone *time.Location) string {
	return now.In(zone).Format("2006-01")
}

func usageTimeInput(q url.Values, key string, zone *time.Location) (string, error) {
	instant := q.Get(key + "_at")
	date := q.Get(key + "_date")
	if date == "" {
		return instant, nil
	}
	day, err := time.Parse(time.DateOnly, date)
	if instant != "" || err != nil || day.Year() < 1 || day.Format(time.DateOnly) != date {
		return "", invalid
	}
	if key == "end" {
		day = day.AddDate(0, 0, 1)
	}
	boundary := billingBoundary(day, zone).UTC()
	if boundary.Year() < 1 || boundary.Year() > 9999 {
		return "", invalid
	}
	return boundary.Format(time.RFC3339), nil
}
