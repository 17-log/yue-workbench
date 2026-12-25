package skillpack

import (
	"regexp"
	"strings"
)

// SkillMarkerPattern matches both Markdown and JSON with HTML escaping.
const SkillMarkerPattern = `(?:<|\\u003c)!--\s*yue:skill=([a-z0-9]+(?:-[a-z0-9]+)*)@([0-9A-Za-z._-]{1,32})\s*--(?:>|\\u003e)`

var (
	skillMarker    = regexp.MustCompile(SkillMarkerPattern)
	markerVersion  = regexp.MustCompile(`^[0-9A-Za-z._-]{1,32}$`)
	frontmatterEnd = regexp.MustCompile(`(?m)^---[ \t]*\r?$`)
)

// FindSkillMarkers returns byte offsets for each marker, slug and version.
func FindSkillMarkers(body []byte) [][]int {
	return skillMarker.FindAllSubmatchIndex(body, -1)
}

// Split at the original closing delimiter without re-encoding the YAML.
func markerParts(md string) (head, body string) {
	first, rest, ok := strings.Cut(md, "\n")
	if ok && strings.TrimRight(strings.TrimPrefix(first, "\ufeff"), " \t\r") == "---" {
		if end := frontmatterEnd.FindStringIndex(rest); end != nil {
			body = strings.TrimPrefix(rest[end[1]:], "\n")
			return md[:len(md)-len(body)], body
		}
	}
	return "", md
}

// IsSkillMarkerLine recognizes a standalone Markdown marker, never adjacent text.
func IsSkillMarkerLine(line string) bool {
	text := strings.TrimSpace(line)
	return strings.HasPrefix(text, "<!--") && skillMarker.FindString(text) == text
}

// StripSkillMarker removes standalone marker lines, preserving inline examples.
func StripSkillMarker(md string) string {
	if !strings.Contains(md, "yue:skill=") {
		return md
	}
	head, body := markerParts(md)
	var out strings.Builder
	out.WriteString(head)
	for line := range strings.SplitAfterSeq(body, "\n") {
		if IsSkillMarkerLine(line) {
			continue
		}
		out.WriteString(line)
	}
	return out.String()
}

// InjectSkillMarker places the published identity on the first Markdown body line.
func InjectSkillMarker(md, slug, version string) string {
	md = StripSkillMarker(md)
	if !IsValidSlug(slug) || !markerVersion.MatchString(version) {
		return md
	}
	head, body := markerParts(md)
	nl := "\n"
	if strings.HasPrefix(md, "---\r\n") {
		nl = "\r\n"
	}
	if head != "" && !strings.HasSuffix(head, "\n") {
		head += nl
	}
	return head + "<!-- yue:skill=" + slug + "@" + version + " -->" + nl + body
}
