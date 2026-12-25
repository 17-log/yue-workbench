package protocol

import (
	"strconv"
	"time"
)

const SampleRunHeader = "X-YUE-Sample-Run"
const DesktopSamplePrefix = "YUE_DESKTOP_SAMPLE "
const DesktopSampleLifetime = 20 * time.Minute
const SampleUsagePending = "SAMPLE_USAGE_UNCONFIRMED"

type SampleUsage struct {
	Run     string `json:"sample_run_id"`
	Model   string `json:"model_name,omitempty"`
	Count   int    `json:"request_count"`
	Settled int    `json:"settled_count"`
	Charge  string `json:"charge_micro_cny"`
}

func (u SampleUsage) Ready() bool {
	return u.Count > 0 && u.Count == u.Settled
}

func (u SampleUsage) Valid(run string) bool {
	charge, err := strconv.ParseInt(u.Charge, 10, 64)
	return u.Run == run && u.Count >= u.Settled && u.Settled >= 0 && err == nil && charge >= 0
}
