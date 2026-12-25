package skillpack

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

type Guide struct {
	Example      string `json:"example"`
	SampleInput  string `json:"sample_input"`
	Output       string `json:"output"`
	Troubleshoot string `json:"troubleshoot"`
}

var ErrGuide = errors.New("SKILL_GUIDE_REQUIRED")

// SkillFrontmatter represents clean Agent Skills SKILL.md YAML frontmatter.
type SkillFrontmatter struct {
	Name        string         `yaml:"name"`
	Description string         `yaml:"description"`
	Metadata    map[string]any `yaml:"metadata,omitempty"`
}

func (g Guide) valid() bool {
	for _, value := range []string{g.Example, g.SampleInput, g.Output, g.Troubleshoot} {
		if !utf8.ValidString(value) || strings.TrimSpace(value) == "" || utf8.RuneCountInString(value) > 2000 ||
			strings.ContainsFunc(value, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' }) {
			return false
		}
	}
	return true
}

// BuildSkillDescription builds a Codex-friendly SKILL.md description that
// naturally includes the display_name alongside the summary so Chinese/localized
// prompts such as "用客户晨会这个技能..." match accurately in Codex.
func BuildSkillDescription(displayName, summary string) string {
	name := strings.TrimSpace(displayName)
	sum := strings.TrimSpace(summary)
	if name == "" {
		return truncateRunes(sum, 1000)
	}
	if sum == "" {
		return truncateRunes(name, 1000)
	}
	if strings.Contains(strings.ToLower(sum), strings.ToLower(name)) {
		return truncateRunes(sum, 1000)
	}
	if ContainsCJK(name) {
		return truncateRunes(name+"："+sum, 1000)
	}
	return truncateRunes(name+": "+sum, 1000)
}

// BuildSkillMarkdown produces a clean Agent Skills standard SKILL.md with
// zero proprietary metadata.yue_* frontmatter pollution.
func BuildSkillMarkdown(slug, displayName, summary, body string) (string, error) {
	cleanSlug := strings.TrimSpace(slug)
	if !IsValidSlug(cleanSlug) {
		return "", errors.New("SKILL_FRONTMATTER")
	}
	desc := BuildSkillDescription(displayName, summary)
	if desc == "" {
		desc = cleanSlug
	}
	cleanBody := strings.TrimSpace(body)
	if cleanBody == "" {
		title := strings.TrimSpace(displayName)
		if title == "" {
			title = cleanSlug
		}
		cleanBody = "# " + title + "\n\n" + desc
	}
	fm := SkillFrontmatter{
		Name:        cleanSlug,
		Description: desc,
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(fm); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return fmt.Sprintf("---\n%s---\n\n%s\n", buf.String(), cleanBody), nil
}

// GuideMarkdown emits clean Agent Skills SKILL.md frontmatter without injecting
// proprietary metadata.yue_* fields. Guide fields are stored in DB/manifest
// metadata rather than polluting SKILL.md.
func GuideMarkdown(slug, description, body string, guide Guide) (string, error) {
	cleanSlug := strings.TrimSpace(slug)
	desc := strings.TrimSpace(description)
	cleanBody := strings.TrimSpace(body)
	if cleanSlug == "" || desc == "" || cleanBody == "" {
		return "", errors.New("SKILL_FRONTMATTER")
	}
	fm := SkillFrontmatter{
		Name:        cleanSlug,
		Description: desc,
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(fm); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return fmt.Sprintf("---\n%s---\n\n%s\n", buf.String(), cleanBody), nil
}

// ParseSkillMarkdown parses SKILL.md into frontmatter and markdown body.
// If no YAML frontmatter is present, hasFrontmatter is false and body contains
// the full normalized text.
func ParseSkillMarkdown(raw []byte) (fm SkillFrontmatter, body string, hasFrontmatter bool, err error) {
	if !utf8.Valid(raw) {
		return SkillFrontmatter{}, "", false, errors.New("SKILL_FRONTMATTER")
	}
	head, content, ok := markdownParts(raw)
	if !ok {
		text := strings.TrimPrefix(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\ufeff")
		return SkillFrontmatter{}, strings.TrimSpace(text), false, nil
	}
	if err := yaml.Unmarshal([]byte(head), &fm); err != nil {
		return SkillFrontmatter{}, "", true, errors.New("SKILL_FRONTMATTER")
	}
	fm.Name = strings.TrimSpace(fm.Name)
	fm.Description = strings.TrimSpace(fm.Description)
	return fm, strings.TrimSpace(content), true, nil
}

// NormalizeSkillMarkdown normalizes arbitrary user-supplied SKILL.md bytes into
// clean standard SKILL.md with:
//   - ASCII kebab-case `name:` matching slug
//   - `description:` naturally including display_name + summary
//   - proprietary `metadata.yue_*` keys stripped
//   - preserved original Chinese/localized display_name and summary returned to caller
func NormalizeSkillMarkdown(raw []byte, slug, displayName, summary string) (normalized string, outDisplayName string, outSummary string, err error) {
	fm, body, _, parseErr := ParseSkillMarkdown(raw)
	if parseErr != nil {
		return "", "", "", parseErr
	}

	outDisplayName = strings.TrimSpace(displayName)
	if outDisplayName == "" && fm.Name != "" {
		outDisplayName = fm.Name
	}
	if outDisplayName == "" {
		outDisplayName = firstMarkdownHeading(body)
	}
	if outDisplayName == "" {
		outDisplayName = strings.TrimSpace(slug)
	}

	outSummary = strings.TrimSpace(summary)
	if outSummary == "" && fm.Description != "" {
		outSummary = fm.Description
	}
	if outSummary == "" {
		outSummary = outDisplayName
	}

	cleanSlug := strings.TrimSpace(slug)
	if !IsValidSlug(cleanSlug) {
		cleanSlug = GenerateSlug(outDisplayName)
	}

	cleanDesc := BuildSkillDescription(outDisplayName, outSummary)
	if body == "" {
		body = "# " + outDisplayName + "\n\n" + outSummary
	}

	// Preserve non-yue_* metadata if present; strip legacy yue_* pollution.
	var cleanMeta map[string]any
	if len(fm.Metadata) > 0 {
		for k, v := range fm.Metadata {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(k)), "yue_") {
				continue
			}
			if cleanMeta == nil {
				cleanMeta = make(map[string]any)
			}
			cleanMeta[k] = v
		}
	}

	outFM := SkillFrontmatter{
		Name:        cleanSlug,
		Description: cleanDesc,
		Metadata:    cleanMeta,
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(outFM); err != nil {
		return "", "", "", err
	}
	if err := enc.Close(); err != nil {
		return "", "", "", err
	}
	return fmt.Sprintf("---\n%s---\n\n%s\n", buf.String(), body), outDisplayName, outSummary, nil
}

func firstMarkdownHeading(body string) string {
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			title := strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
			if title != "" {
				return title
			}
		}
	}
	return ""
}

// ReadGuide reads optional legacy guide metadata from the SKILL.md of a checked
// package. Modern clean packages store guide metadata in the database rather
// than SKILL.md frontmatter; callers treat ErrGuide as optional.
func ReadGuide(archive []byte) (Guide, error) {
	var result Guide
	z, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return result, err
	}
	for _, f := range z.File {
		if f.Name != "SKILL.md" {
			continue
		}
		const maxGuideSource = 128_000
		if f.UncompressedSize64 > maxGuideSource {
			return result, ErrGuide
		}
		body, err := readEntry(f, maxGuideSource)
		if err != nil || len(body) > maxGuideSource {
			return result, errors.Join(ErrGuide, err)
		}
		head, _, ok := markdownParts(body)
		if !ok {
			return result, ErrGuide
		}
		var h struct {
			Metadata map[string]any `yaml:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(head), &h); err != nil {
			return result, ErrGuide
		}
		get := func(key string) string {
			v, ok := h.Metadata[key]
			if !ok || v == nil {
				return ""
			}
			return strings.TrimSpace(fmt.Sprint(v))
		}
		result = Guide{get("yue_example"), get("yue_sample_input"), get("yue_output"), get("yue_troubleshoot")}
		if !result.valid() {
			return Guide{}, ErrGuide
		}
		return result, nil
	}
	return result, ErrGuide
}
