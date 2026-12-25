package skillpack

import (
	"bytes"
	"fmt"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"
)

// OpenAIYAMLPath is the standard relative path Codex reads for localized
// display_name, short_description, default_prompt, invocation policy, and
// optional tool dependencies.
const OpenAIYAMLPath = "agents/openai.yaml"

// OpenAIYAML mirrors Codex's standard agents/openai.yaml schema.
type OpenAIYAML struct {
	Interface    OpenAIInterface     `yaml:"interface"`
	Policy       OpenAIPolicy        `yaml:"policy"`
	Dependencies *OpenAIDependencies `yaml:"dependencies,omitempty"`
}

type OpenAIInterface struct {
	DisplayName      string `yaml:"display_name"`
	ShortDescription string `yaml:"short_description"`
	DefaultPrompt    string `yaml:"default_prompt,omitempty"`
}

type OpenAIPolicy struct {
	AllowImplicitInvocation bool `yaml:"allow_implicit_invocation"`
}

type OpenAIDependencies struct {
	Tools []OpenAIToolDep `yaml:"tools,omitempty"`
}

type OpenAIToolDep struct {
	Type        string `yaml:"type"`
	Value       string `yaml:"value"`
	Description string `yaml:"description,omitempty"`
}

// ContainsCJK reports whether s contains any Han / CJK ideograph rune.
func ContainsCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// BuildOpenAIYAML generates Codex's standard agents/openai.yaml bytes with
// clean UTF-8 (preserving Chinese display_name/short_description/default_prompt),
// allow_implicit_invocation: true, and optional dependencies.tools entries.
func BuildOpenAIYAML(displayName, shortDesc, defaultPrompt string, toolDeps []string) []byte {
	name := strings.TrimSpace(displayName)
	desc := strings.TrimSpace(shortDesc)
	prompt := strings.TrimSpace(defaultPrompt)
	if name == "" {
		name = desc
	}
	if desc == "" {
		desc = name
	}
	if prompt == "" && name != "" {
		if ContainsCJK(name) || ContainsCJK(desc) {
			if desc != "" && desc != name {
				prompt = fmt.Sprintf("用「%s」这个技能帮我处理：%s", name, truncateRunes(desc, 64))
			} else {
				prompt = fmt.Sprintf("用「%s」这个技能帮我完成当前任务", name)
			}
		} else {
			if desc != "" && !strings.EqualFold(desc, name) {
				prompt = fmt.Sprintf("Use the %s skill to %s", name, truncateRunes(desc, 80))
			} else {
				prompt = fmt.Sprintf("Use the %s skill for this task", name)
			}
		}
	}

	doc := OpenAIYAML{
		Interface: OpenAIInterface{
			DisplayName:      name,
			ShortDescription: desc,
			DefaultPrompt:    prompt,
		},
		Policy: OpenAIPolicy{
			AllowImplicitInvocation: true,
		},
	}

	if len(toolDeps) > 0 {
		seen := make(map[string]bool, len(toolDeps))
		tools := make([]OpenAIToolDep, 0, len(toolDeps))
		for _, raw := range toolDeps {
			item := strings.TrimSpace(raw)
			if item == "" {
				continue
			}
			toolType := "connector"
			lower := strings.ToLower(item)
			switch {
			case lower == "dws", lower == "lark", strings.HasSuffix(lower, "-cli"), strings.HasSuffix(lower, "_cli"):
				toolType = "cli"
			case strings.HasSuffix(lower, "-mcp"), strings.HasSuffix(lower, "_mcp"):
				toolType = "mcp"
			}
			toolVal := item
			if prefix, rest, ok := strings.Cut(item, ":"); ok {
				p := strings.ToLower(strings.TrimSpace(prefix))
				r := strings.TrimSpace(rest)
				if r != "" && (p == "mcp" || p == "cli" || p == "connector" || p == "env") {
					toolType = p
					toolVal = r
				}
			}
			key := toolType + ":" + strings.ToLower(toolVal)
			if seen[key] {
				continue
			}
			seen[key] = true
			tools = append(tools, OpenAIToolDep{
				Type:  toolType,
				Value: toolVal,
			})
		}
		if len(tools) > 0 {
			doc.Dependencies = &OpenAIDependencies{Tools: tools}
		}
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	_ = enc.Encode(doc)
	_ = enc.Close()
	return buf.Bytes()
}

// ParseOpenAIYAML decodes an agents/openai.yaml file.
func ParseOpenAIYAML(data []byte) (OpenAIYAML, error) {
	var doc OpenAIYAML
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return OpenAIYAML{}, err
	}
	doc.Interface.DisplayName = strings.TrimSpace(doc.Interface.DisplayName)
	doc.Interface.ShortDescription = strings.TrimSpace(doc.Interface.ShortDescription)
	doc.Interface.DefaultPrompt = strings.TrimSpace(doc.Interface.DefaultPrompt)
	return doc, nil
}

func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", " "), "\n", " "))
	runes := []rune(s)
	if len(runes) <= max || max <= 0 {
		return s
	}
	return strings.TrimSpace(string(runes[:max])) + "..."
}
