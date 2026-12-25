package skillpack

import "testing"

func TestBuildOpenAIYAMLToolTypes(t *testing.T) {
	for _, tc := range []struct{ input, kind, value string }{
		{"dingtalk-cli", "cli", "dingtalk-cli"}, {"dingtalk_cli", "cli", "dingtalk_cli"},
		{"dws", "cli", "dws"}, {"feishu-cli", "cli", "feishu-cli"}, {"feishu_cli", "cli", "feishu_cli"},
		{"lark", "cli", "lark"}, {"lark-cli", "cli", "lark-cli"},
		{"wecom-cli", "cli", "wecom-cli"}, {"wecom_cli", "cli", "wecom_cli"},
		{"DWS", "cli", "DWS"}, {"LaRk", "cli", "LaRk"},
		{"other-CLI", "cli", "other-CLI"}, {"new_cli", "cli", "new_cli"},
		{"other-mcp", "mcp", "other-mcp"}, {"test_MCP", "mcp", "test_MCP"},
		{"unknown", "connector", "unknown"}, {"mcp:dws", "mcp", "dws"},
		{"CLI:foo-mcp", "cli", "foo-mcp"}, {"env:lark", "env", "lark"},
		{"connector:test-cli", "connector", "test-cli"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			doc, err := ParseOpenAIYAML(BuildOpenAIYAML("Example", "summary", "", []string{tc.input}))
			if err != nil || doc.Dependencies == nil || len(doc.Dependencies.Tools) != 1 {
				t.Fatalf("dependencies = %+v, err = %v", doc.Dependencies, err)
			}
			if got := doc.Dependencies.Tools[0]; got.Type != tc.kind || got.Value != tc.value {
				t.Fatalf("got %+v, want %s:%s", got, tc.kind, tc.value)
			}
		})
	}
}
