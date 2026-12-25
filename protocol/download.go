package protocol

import "time"

type DownloadTicket struct {
	ID        string    `json:"ticket_id"`
	Artifact  string    `json:"artifact_id"`
	Archive   string    `json:"archive_url"`
	Manifest  string    `json:"manifest_url"`
	Signature string    `json:"signature_url"`
	Digest    string    `json:"archive_sha256"`
	Expiry    time.Time `json:"expires_at"`
}
