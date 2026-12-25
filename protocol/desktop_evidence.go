package protocol

type DesktopEvidenceInput struct {
	Output       string `json:"output_sha256"`
	Config       string `json:"config_sha256"`
	SkillVersion string `json:"skill_version_id"`
	SkillDigest  string `json:"skill_archive_sha256"`
	Agent        string `json:"agent_version"`
}

type DesktopEvidenceSubmission struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}
