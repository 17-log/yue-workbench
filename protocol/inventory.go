package protocol

const MeetingSkillSlug = "yue-meeting-notes"
const MeetingSmokeID = "0d965806-4ee7-43f4-bc7e-2b68dcb32e0b"
const DocumentDigestSkillSlug = "yue-document-digest"
const DocumentDigestSmokeID = "e54f731b-52e5-43f9-860a-05b98ca98209"
const SampleSkillHeader = "X-YUE-Sample-Skill-Version"

func MeetingSmoke(slug string, smoke *string) bool {
	return slug == MeetingSkillSlug && smoke != nil && *smoke == MeetingSmokeID
}

func DocumentDigestSmoke(slug string, smoke *string) bool {
	return slug == DocumentDigestSkillSlug && smoke != nil && *smoke == DocumentDigestSmokeID
}

type InstallationObservation struct {
	Device     string  `json:"device_id"`
	Skill      string  `json:"skill_id"`
	Desired    *string `json:"desired_version_id"`
	Applied    *string `json:"applied_version_id"`
	Observed   *string `json:"observed_version_id"`
	Digest     *string `json:"observed_digest"`
	Discovered string  `json:"host_discovered"`
	Smoke      string  `json:"smoke_verified"`
	Evidence   string  `json:"evidence_type"`
	Verified   *string `json:"verified_at"`
	LastTask   *string `json:"last_task_id"`
	SampleRun  *string `json:"sample_run_id,omitempty"`
}

type InventoryInput struct {
	ObservedAt string                    `json:"observed_at"`
	Skills     []InstallationObservation `json:"installations"`
}
