package management

import (
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/17-log/yue-workbench/protocol"
)

type taskReport struct {
	event       protocol.TaskEventInput
	modern      bool
	code        string
	validation  *protocol.Validation
	fingerprint string
}

func readTaskEvent(w http.ResponseWriter, r *http.Request) (taskReport, error) {
	var report taskReport
	raw, fields, err := readDeviceReport(w, r)
	if err != nil {
		return report, err
	}
	q := &report.event
	report.modern = fields["sequence"] != nil
	if report.modern {
		if len(fields) != 8 || decodeDeviceReport(raw, q) != nil || q.Sequence < 1 {
			return report, invalid
		}
		occurred, ok := protocol.ParseWireTime(q.Occurred)
		if !ok || occurred.After(time.Now().Add(2*time.Minute)) {
			return report, invalid
		}
		if q.Error != nil {
			if !diagnosticCode.MatchString(q.Error.Code) || utf8.RuneCountInString(q.Error.Message) > 2000 ||
				q.Error.Trace == "" || utf8.RuneCountInString(q.Error.Trace) > 128 || q.Error.Details == nil {
				return report, invalid
			}
			report.code = q.Error.Code
		}
		if q.Result != nil {
			if !q.Result.Validation.Valid(occurred) || (q.Result.Applied != nil && !validUUID(*q.Result.Applied)) ||
				(q.Result.Observed != nil && !validUUID(*q.Result.Observed)) || (q.Result.Digest != nil && !protocol.IsSHA256(*q.Result.Digest)) {
				return report, invalid
			}
			flat := q.Result.Validation.Basic()
			report.validation = &flat
		}
		report.fingerprint = protocol.SHA([]byte(j(q)))
	} else {
		var legacy struct {
			Generation int                  `json:"lease_generation"`
			Key        string               `json:"event_id"`
			State      string               `json:"state"`
			Stage      string               `json:"stage"`
			Error      string               `json:"error_code"`
			Validation *protocol.Validation `json:"validation,omitempty"`
		}
		if err = decodeDeviceReport(raw, &legacy); err != nil || (legacy.Error != "" && !diagnosticCode.MatchString(legacy.Error)) ||
			(legacy.Validation != nil && !legacy.Validation.Valid()) {
			return report, invalid
		}
		q.ID, q.Generation, q.State, q.Stage = legacy.Key, legacy.Generation, legacy.State, legacy.Stage
		q.Occurred = protocol.WireTime(time.Now())
		report.code, report.validation = legacy.Error, legacy.Validation
		report.fingerprint = protocol.SHA([]byte(j(legacy)))
	}
	if !validUUID(q.ID) || q.Generation < 1 || utf8.RuneCountInString(q.Stage) > 80 || !taskTransition("leased", q.State) {
		return report, invalid
	}
	return report, nil
}

func taskTransition(before, next string) bool {
	switch next {
	case "waiting_user":
		return before == "leased" || before == "waiting_user"
	case "running", "succeeded", "failed", "canceled":
		return before == "leased" || before == "waiting_user" || before == "running"
	}
	return false
}

func taskEventReply(w http.ResponseWriter, modern, duplicate bool, state string, sequence int64) {
	if !modern {
		respond(w, 200, map[string]bool{"accepted": true})
		return
	}
	respond(w, 200, protocol.TaskEventReceipt{Accepted: true, Duplicate: duplicate, State: state, Sequence: sequence})
}
