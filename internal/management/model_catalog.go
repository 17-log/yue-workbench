package management

import (
	"math"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
)

func fxCNYPerUSD() float64 {
	rate, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("YUE_FX_CNY_PER_USD")), 64)
	if err == nil && rate > 0 && !math.IsNaN(rate) && !math.IsInf(rate, 0) {
		return rate
	}
	return 7.25
}

// ModelCatalogPreset represents a built-in CNY pricing & context-window template
// for mainstream enterprise AI models across domestic and international providers.
type ModelCatalogPreset struct {
	Model               string  `json:"model"`
	DisplayName         string  `json:"display_name"`
	Provider            string  `json:"provider"`
	Protocol            string  `json:"protocol"`
	OfficialInputCNY1M  float64 `json:"official_input_cny_1m"`
	OfficialCachedCNY1M float64 `json:"official_cached_cny_1m"`
	OfficialOutputCNY1M float64 `json:"official_output_cny_1m"`
	InputLimit          int64   `json:"input_limit"`
	OutputLimit         int64   `json:"output_limit"`
}

// builtinModelCatalog is the pricing SSOT in CNY per million tokens. USD-based
// presets use 7.25 CNY/USD. Keep portal-biz.js presets in sync with these values.
var builtinModelCatalog = []ModelCatalogPreset{
	// DeepSeek
	{Model: "deepseek-chat", DisplayName: "DeepSeek V3", Provider: "deepseek", Protocol: "chat_completions", OfficialInputCNY1M: 2.0, OfficialCachedCNY1M: 0.5, OfficialOutputCNY1M: 8.0, InputLimit: 128000, OutputLimit: 8192},
	{Model: "deepseek-reasoner", DisplayName: "DeepSeek R1 (深度思考)", Provider: "deepseek", Protocol: "chat_completions", OfficialInputCNY1M: 4.0, OfficialCachedCNY1M: 1.0, OfficialOutputCNY1M: 16.0, InputLimit: 128000, OutputLimit: 32768},
	{Model: "deepseek-v3.2", DisplayName: "DeepSeek V3.2", Provider: "deepseek", Protocol: "chat_completions", OfficialInputCNY1M: 2.0, OfficialCachedCNY1M: 0.2, OfficialOutputCNY1M: 3.0, InputLimit: 128000, OutputLimit: 16384},
	{Model: "deepseek-v4.1-flash", DisplayName: "DeepSeek V4.1 Flash", Provider: "deepseek", Protocol: "chat_completions", OfficialInputCNY1M: 1.0, OfficialCachedCNY1M: 0.1, OfficialOutputCNY1M: 2.0, InputLimit: 128000, OutputLimit: 16384},
	{Model: "deepseek-coder", DisplayName: "DeepSeek Coder", Provider: "deepseek", Protocol: "chat_completions", OfficialInputCNY1M: 1.0, OfficialCachedCNY1M: 0.25, OfficialOutputCNY1M: 2.0, InputLimit: 128000, OutputLimit: 8192},

	// Alibaba Bailian / Qwen (通义千问 / 百炼)
	{Model: "qwen3.5-plus", DisplayName: "通义千问 Qwen3.5 Plus", Provider: "dashscope", Protocol: "chat_completions", OfficialInputCNY1M: 0.8, OfficialCachedCNY1M: 0.2, OfficialOutputCNY1M: 2.0, InputLimit: 262144, OutputLimit: 16384},
	{Model: "qwen3.5-max", DisplayName: "通义千问 Qwen3.5 Max", Provider: "dashscope", Protocol: "chat_completions", OfficialInputCNY1M: 2.4, OfficialCachedCNY1M: 0.6, OfficialOutputCNY1M: 9.6, InputLimit: 262144, OutputLimit: 16384},
	{Model: "qwen-max", DisplayName: "通义千问 Max", Provider: "dashscope", Protocol: "chat_completions", OfficialInputCNY1M: 2.4, OfficialCachedCNY1M: 0.96, OfficialOutputCNY1M: 9.6, InputLimit: 131072, OutputLimit: 8192},
	{Model: "qwen-max-latest", DisplayName: "通义千问 Max (Latest)", Provider: "dashscope", Protocol: "chat_completions", OfficialInputCNY1M: 2.4, OfficialCachedCNY1M: 0.96, OfficialOutputCNY1M: 9.6, InputLimit: 131072, OutputLimit: 8192},
	{Model: "qwen-plus", DisplayName: "通义千问 Plus", Provider: "dashscope", Protocol: "chat_completions", OfficialInputCNY1M: 0.8, OfficialCachedCNY1M: 0.2, OfficialOutputCNY1M: 2.0, InputLimit: 131072, OutputLimit: 8192},
	{Model: "qwen-plus-latest", DisplayName: "通义千问 Plus (Latest)", Provider: "dashscope", Protocol: "chat_completions", OfficialInputCNY1M: 0.8, OfficialCachedCNY1M: 0.2, OfficialOutputCNY1M: 2.0, InputLimit: 131072, OutputLimit: 8192},
	{Model: "qwen-turbo", DisplayName: "通义千问 Turbo", Provider: "dashscope", Protocol: "chat_completions", OfficialInputCNY1M: 0.3, OfficialCachedCNY1M: 0.08, OfficialOutputCNY1M: 0.6, InputLimit: 131072, OutputLimit: 8192},
	{Model: "qwen-long", DisplayName: "通义千问 Long (长文档)", Provider: "dashscope", Protocol: "chat_completions", OfficialInputCNY1M: 0.5, OfficialCachedCNY1M: 0.1, OfficialOutputCNY1M: 2.0, InputLimit: 1000000, OutputLimit: 8192},
	{Model: "qwen3-235b-a22b", DisplayName: "Qwen3 235B A22B", Provider: "dashscope", Protocol: "chat_completions", OfficialInputCNY1M: 2.0, OfficialCachedCNY1M: 0.5, OfficialOutputCNY1M: 8.0, InputLimit: 131072, OutputLimit: 16384},
	{Model: "qwen3-32b", DisplayName: "Qwen3 32B", Provider: "dashscope", Protocol: "chat_completions", OfficialInputCNY1M: 1.0, OfficialCachedCNY1M: 0.25, OfficialOutputCNY1M: 4.0, InputLimit: 131072, OutputLimit: 16384},
	{Model: "qwen3-coder-plus", DisplayName: "Qwen3 Coder Plus", Provider: "dashscope", Protocol: "chat_completions", OfficialInputCNY1M: 3.5, OfficialCachedCNY1M: 0.7, OfficialOutputCNY1M: 7.0, InputLimit: 262144, OutputLimit: 32768},
	{Model: "qwen-coder-plus", DisplayName: "通义灵码 Coder Plus", Provider: "dashscope", Protocol: "chat_completions", OfficialInputCNY1M: 3.5, OfficialCachedCNY1M: 0.7, OfficialOutputCNY1M: 7.0, InputLimit: 131072, OutputLimit: 8192},
	{Model: "qwen-vl-max", DisplayName: "通义千问 VL Max (视觉)", Provider: "dashscope", Protocol: "chat_completions", OfficialInputCNY1M: 3.0, OfficialCachedCNY1M: 1.2, OfficialOutputCNY1M: 9.0, InputLimit: 131072, OutputLimit: 8192},
	{Model: "qwq-plus", DisplayName: "通义千问 QwQ Plus (推理)", Provider: "dashscope", Protocol: "chat_completions", OfficialInputCNY1M: 1.6, OfficialCachedCNY1M: 0.4, OfficialOutputCNY1M: 4.0, InputLimit: 131072, OutputLimit: 16384},

	// Anthropic Claude (换算人民币官方指导价 ~7.25 汇率)
	{Model: "claude-opus-4-6", DisplayName: "Claude Opus 4.6", Provider: "anthropic", Protocol: "anthropic", OfficialInputCNY1M: 36.25, OfficialCachedCNY1M: 3.63, OfficialOutputCNY1M: 181.25, InputLimit: 200000, OutputLimit: 32768},
	{Model: "claude-sonnet-4-6", DisplayName: "Claude Sonnet 4.6", Provider: "anthropic", Protocol: "anthropic", OfficialInputCNY1M: 21.75, OfficialCachedCNY1M: 2.18, OfficialOutputCNY1M: 108.75, InputLimit: 200000, OutputLimit: 64000},
	{Model: "claude-sonnet-4-5", DisplayName: "Claude Sonnet 4.5", Provider: "anthropic", Protocol: "anthropic", OfficialInputCNY1M: 21.75, OfficialCachedCNY1M: 2.18, OfficialOutputCNY1M: 108.75, InputLimit: 200000, OutputLimit: 64000},
	{Model: "claude-sonnet-4-5-20250929", DisplayName: "Claude Sonnet 4.5 (20250929)", Provider: "anthropic", Protocol: "anthropic", OfficialInputCNY1M: 21.75, OfficialCachedCNY1M: 2.18, OfficialOutputCNY1M: 108.75, InputLimit: 200000, OutputLimit: 64000},
	{Model: "claude-opus-4", DisplayName: "Claude Opus 4", Provider: "anthropic", Protocol: "anthropic", OfficialInputCNY1M: 108.75, OfficialCachedCNY1M: 10.88, OfficialOutputCNY1M: 543.75, InputLimit: 200000, OutputLimit: 32768},
	{Model: "claude-3-7-sonnet-20250219", DisplayName: "Claude 3.7 Sonnet", Provider: "anthropic", Protocol: "anthropic", OfficialInputCNY1M: 21.75, OfficialCachedCNY1M: 2.18, OfficialOutputCNY1M: 108.75, InputLimit: 200000, OutputLimit: 64000},
	{Model: "claude-3-5-sonnet-20241022", DisplayName: "Claude 3.5 Sonnet", Provider: "anthropic", Protocol: "anthropic", OfficialInputCNY1M: 21.75, OfficialCachedCNY1M: 2.18, OfficialOutputCNY1M: 108.75, InputLimit: 200000, OutputLimit: 8192},
	{Model: "claude-haiku-4-5", DisplayName: "Claude Haiku 4.5", Provider: "anthropic", Protocol: "anthropic", OfficialInputCNY1M: 7.25, OfficialCachedCNY1M: 0.73, OfficialOutputCNY1M: 36.25, InputLimit: 200000, OutputLimit: 16384},
	{Model: "claude-3-5-haiku-20241022", DisplayName: "Claude 3.5 Haiku", Provider: "anthropic", Protocol: "anthropic", OfficialInputCNY1M: 5.80, OfficialCachedCNY1M: 0.58, OfficialOutputCNY1M: 29.00, InputLimit: 200000, OutputLimit: 8192},

	// OpenAI (换算人民币官方指导价 ~7.25 汇率)
	{Model: "gpt-5.4", DisplayName: "GPT-5.4", Provider: "openai", Protocol: "both", OfficialInputCNY1M: 14.50, OfficialCachedCNY1M: 1.45, OfficialOutputCNY1M: 108.75, InputLimit: 400000, OutputLimit: 65536},
	{Model: "gpt-5.3-codex", DisplayName: "GPT-5.3 Codex", Provider: "openai", Protocol: "both", OfficialInputCNY1M: 12.69, OfficialCachedCNY1M: 1.27, OfficialOutputCNY1M: 101.50, InputLimit: 400000, OutputLimit: 65536},
	{Model: "gpt-5.2-codex", DisplayName: "GPT-5.2 Codex", Provider: "openai", Protocol: "both", OfficialInputCNY1M: 12.69, OfficialCachedCNY1M: 1.27, OfficialOutputCNY1M: 101.50, InputLimit: 272000, OutputLimit: 65536},
	{Model: "gpt-5.2", DisplayName: "GPT-5.2", Provider: "openai", Protocol: "both", OfficialInputCNY1M: 12.69, OfficialCachedCNY1M: 1.27, OfficialOutputCNY1M: 101.50, InputLimit: 272000, OutputLimit: 65536},
	{Model: "gpt-5", DisplayName: "GPT-5", Provider: "openai", Protocol: "both", OfficialInputCNY1M: 9.06, OfficialCachedCNY1M: 0.91, OfficialOutputCNY1M: 72.50, InputLimit: 272000, OutputLimit: 65536},
	{Model: "gpt-5-mini", DisplayName: "GPT-5 Mini", Provider: "openai", Protocol: "both", OfficialInputCNY1M: 1.81, OfficialCachedCNY1M: 0.18, OfficialOutputCNY1M: 14.50, InputLimit: 272000, OutputLimit: 32768},
	{Model: "gpt-4.1", DisplayName: "GPT-4.1", Provider: "openai", Protocol: "both", OfficialInputCNY1M: 14.50, OfficialCachedCNY1M: 3.63, OfficialOutputCNY1M: 58.00, InputLimit: 1000000, OutputLimit: 32768},
	{Model: "gpt-4.1-mini", DisplayName: "GPT-4.1 Mini", Provider: "openai", Protocol: "both", OfficialInputCNY1M: 2.90, OfficialCachedCNY1M: 0.73, OfficialOutputCNY1M: 11.60, InputLimit: 1000000, OutputLimit: 32768},
	{Model: "gpt-4.1-nano", DisplayName: "GPT-4.1 Nano", Provider: "openai", Protocol: "both", OfficialInputCNY1M: 0.73, OfficialCachedCNY1M: 0.18, OfficialOutputCNY1M: 2.90, InputLimit: 1000000, OutputLimit: 32768},
	{Model: "gpt-4o", DisplayName: "GPT-4o", Provider: "openai", Protocol: "both", OfficialInputCNY1M: 18.13, OfficialCachedCNY1M: 9.06, OfficialOutputCNY1M: 72.50, InputLimit: 128000, OutputLimit: 16384},
	{Model: "gpt-4o-mini", DisplayName: "GPT-4o Mini", Provider: "openai", Protocol: "both", OfficialInputCNY1M: 1.09, OfficialCachedCNY1M: 0.54, OfficialOutputCNY1M: 4.35, InputLimit: 128000, OutputLimit: 16384},
	{Model: "o3", DisplayName: "OpenAI o3", Provider: "openai", Protocol: "both", OfficialInputCNY1M: 14.50, OfficialCachedCNY1M: 3.63, OfficialOutputCNY1M: 58.00, InputLimit: 200000, OutputLimit: 65536},
	{Model: "o4-mini", DisplayName: "OpenAI o4-mini", Provider: "openai", Protocol: "both", OfficialInputCNY1M: 7.98, OfficialCachedCNY1M: 2.00, OfficialOutputCNY1M: 31.90, InputLimit: 200000, OutputLimit: 65536},

	// Zhipu GLM (智谱清言 / BigModel)
	{Model: "glm-4.5", DisplayName: "智谱 GLM-4.5", Provider: "zhipu", Protocol: "chat_completions", OfficialInputCNY1M: 0.8, OfficialCachedCNY1M: 0.2, OfficialOutputCNY1M: 2.0, InputLimit: 128000, OutputLimit: 16384},
	{Model: "glm-4.5-air", DisplayName: "智谱 GLM-4.5 Air", Provider: "zhipu", Protocol: "chat_completions", OfficialInputCNY1M: 0.4, OfficialCachedCNY1M: 0.1, OfficialOutputCNY1M: 1.2, InputLimit: 128000, OutputLimit: 16384},
	{Model: "glm-4-plus", DisplayName: "智谱 GLM-4 Plus", Provider: "zhipu", Protocol: "chat_completions", OfficialInputCNY1M: 5.0, OfficialCachedCNY1M: 1.25, OfficialOutputCNY1M: 5.0, InputLimit: 128000, OutputLimit: 8192},
	{Model: "glm-4-flash", DisplayName: "智谱 GLM-4 Flash (免费极速)", Provider: "zhipu", Protocol: "chat_completions", OfficialInputCNY1M: 0.0, OfficialCachedCNY1M: 0.0, OfficialOutputCNY1M: 0.0, InputLimit: 128000, OutputLimit: 4096},

	// Volcengine Doubao (火山方舟 / 豆包)
	{Model: "doubao-seed-1-6", DisplayName: "豆包 Seed 1.6", Provider: "doubao", Protocol: "chat_completions", OfficialInputCNY1M: 0.8, OfficialCachedCNY1M: 0.16, OfficialOutputCNY1M: 2.0, InputLimit: 256000, OutputLimit: 16384},
	{Model: "doubao-seed-1-6-thinking", DisplayName: "豆包 Seed 1.6 Thinking", Provider: "doubao", Protocol: "chat_completions", OfficialInputCNY1M: 0.8, OfficialCachedCNY1M: 0.16, OfficialOutputCNY1M: 8.0, InputLimit: 256000, OutputLimit: 32768},
	{Model: "doubao-1-5-pro-32k", DisplayName: "豆包 1.5 Pro 32K", Provider: "doubao", Protocol: "chat_completions", OfficialInputCNY1M: 0.8, OfficialCachedCNY1M: 0.16, OfficialOutputCNY1M: 2.0, InputLimit: 32768, OutputLimit: 8192},
	{Model: "doubao-1-5-pro-256k", DisplayName: "豆包 1.5 Pro 256K", Provider: "doubao", Protocol: "chat_completions", OfficialInputCNY1M: 5.0, OfficialCachedCNY1M: 1.0, OfficialOutputCNY1M: 9.0, InputLimit: 256000, OutputLimit: 12288},

	// Moonshot Kimi (月之暗面)
	{Model: "kimi-k2", DisplayName: "Kimi K2 (万亿参数)", Provider: "moonshot", Protocol: "chat_completions", OfficialInputCNY1M: 4.0, OfficialCachedCNY1M: 1.0, OfficialOutputCNY1M: 16.0, InputLimit: 131072, OutputLimit: 16384},
	{Model: "kimi-latest", DisplayName: "Kimi Latest", Provider: "moonshot", Protocol: "chat_completions", OfficialInputCNY1M: 2.0, OfficialCachedCNY1M: 0.5, OfficialOutputCNY1M: 10.0, InputLimit: 131072, OutputLimit: 8192},
	{Model: "moonshot-v1-128k", DisplayName: "Moonshot V1 128K", Provider: "moonshot", Protocol: "chat_completions", OfficialInputCNY1M: 10.0, OfficialCachedCNY1M: 2.0, OfficialOutputCNY1M: 30.0, InputLimit: 131072, OutputLimit: 8192},

	// Sub2API Pool Presets
	{Model: "sub2api-codex-pool", DisplayName: "Codex 号池网关 (Sub2API)", Provider: "sub2api", Protocol: "both", OfficialInputCNY1M: 12.69, OfficialCachedCNY1M: 1.27, OfficialOutputCNY1M: 101.50, InputLimit: 272000, OutputLimit: 65536},
	{Model: "sub2api-claude-pool", DisplayName: "Claude Code 号池网关 (Sub2API)", Provider: "sub2api", Protocol: "anthropic", OfficialInputCNY1M: 21.75, OfficialCachedCNY1M: 2.18, OfficialOutputCNY1M: 108.75, InputLimit: 200000, OutputLimit: 64000},

	// Google Gemini (OpenAI-compatible endpoint / 换算人民币官方指导价 ~7.25 汇率)
	{Model: "gemini-3-pro", DisplayName: "Gemini 3 Pro", Provider: "gemini", Protocol: "chat_completions", OfficialInputCNY1M: 14.50, OfficialCachedCNY1M: 3.63, OfficialOutputCNY1M: 87.00, InputLimit: 1000000, OutputLimit: 65536},
	{Model: "gemini-3-flash", DisplayName: "Gemini 3 Flash", Provider: "gemini", Protocol: "chat_completions", OfficialInputCNY1M: 2.18, OfficialCachedCNY1M: 0.54, OfficialOutputCNY1M: 18.13, InputLimit: 1000000, OutputLimit: 65536},
	{Model: "gemini-2.5-pro", DisplayName: "Gemini 2.5 Pro", Provider: "gemini", Protocol: "chat_completions", OfficialInputCNY1M: 9.06, OfficialCachedCNY1M: 2.27, OfficialOutputCNY1M: 72.50, InputLimit: 1000000, OutputLimit: 65536},
	{Model: "gemini-2.5-flash", DisplayName: "Gemini 2.5 Flash", Provider: "gemini", Protocol: "chat_completions", OfficialInputCNY1M: 1.09, OfficialCachedCNY1M: 0.27, OfficialOutputCNY1M: 18.13, InputLimit: 1000000, OutputLimit: 65536},
	{Model: "gemini-2.5-flash-lite", DisplayName: "Gemini 2.5 Flash-Lite", Provider: "gemini", Protocol: "chat_completions", OfficialInputCNY1M: 0.54, OfficialCachedCNY1M: 0.14, OfficialOutputCNY1M: 2.18, InputLimit: 1000000, OutputLimit: 32768},
	{Model: "gemini-2.0-flash", DisplayName: "Gemini 2.0 Flash", Provider: "gemini", Protocol: "chat_completions", OfficialInputCNY1M: 0.73, OfficialCachedCNY1M: 0.18, OfficialOutputCNY1M: 2.90, InputLimit: 1000000, OutputLimit: 8192},

	// Local Ollama / vLLM / SGLang (私有化零外部推理费模板)
	{Model: "qwen3:32b", DisplayName: "本地 Ollama · Qwen3 32B", Provider: "ollama", Protocol: "chat_completions", OfficialInputCNY1M: 0.0, OfficialCachedCNY1M: 0.0, OfficialOutputCNY1M: 0.0, InputLimit: 131072, OutputLimit: 16384},
	{Model: "qwen3:14b", DisplayName: "本地 Ollama · Qwen3 14B", Provider: "ollama", Protocol: "chat_completions", OfficialInputCNY1M: 0.0, OfficialCachedCNY1M: 0.0, OfficialOutputCNY1M: 0.0, InputLimit: 131072, OutputLimit: 16384},
	{Model: "qwen2.5-coder:32b", DisplayName: "本地 Ollama · Qwen2.5 Coder 32B", Provider: "ollama", Protocol: "chat_completions", OfficialInputCNY1M: 0.0, OfficialCachedCNY1M: 0.0, OfficialOutputCNY1M: 0.0, InputLimit: 131072, OutputLimit: 8192},
	{Model: "deepseek-r1:32b", DisplayName: "本地 Ollama · DeepSeek R1 32B", Provider: "ollama", Protocol: "chat_completions", OfficialInputCNY1M: 0.0, OfficialCachedCNY1M: 0.0, OfficialOutputCNY1M: 0.0, InputLimit: 131072, OutputLimit: 16384},
	{Model: "llama3.3:70b", DisplayName: "本地 Ollama · Llama 3.3 70B", Provider: "ollama", Protocol: "chat_completions", OfficialInputCNY1M: 0.0, OfficialCachedCNY1M: 0.0, OfficialOutputCNY1M: 0.0, InputLimit: 131072, OutputLimit: 8192},
	{Model: "gemma3:27b", DisplayName: "本地 Ollama · Gemma 3 27B", Provider: "ollama", Protocol: "chat_completions", OfficialInputCNY1M: 0.0, OfficialCachedCNY1M: 0.0, OfficialOutputCNY1M: 0.0, InputLimit: 131072, OutputLimit: 8192},
	{Model: "vllm-qwen3-coder", DisplayName: "私有 vLLM / SGLang · Qwen3 Coder", Provider: "vllm", Protocol: "chat_completions", OfficialInputCNY1M: 0.0, OfficialCachedCNY1M: 0.0, OfficialOutputCNY1M: 0.0, InputLimit: 131072, OutputLimit: 16384},
}

var dateSuffixPattern = regexp.MustCompile(`-(20\d{6}|20\d{2}-\d{2}-\d{2}|\d{4})$`)

// BuiltinModelCatalog returns a copy of the built-in mainstream CNY model pricing catalog.
func BuiltinModelCatalog() []ModelCatalogPreset {
	out := make([]ModelCatalogPreset, len(builtinModelCatalog))
	copy(out, builtinModelCatalog)
	return out
}

// matchCatalogModel matches an upstream model ID against the built-in CNY catalog,
// supporting exact matches, vendor-prefixed IDs (e.g. "deepseek-ai/DeepSeek-V3" / "openai/gpt-4.1"),
// and dated snapshot suffixes (e.g. "gpt-4.1-2025-04-14", "claude-sonnet-4-5-20251001").
func matchCatalogModel(rawID string) (ModelCatalogPreset, bool) {
	clean := strings.TrimSpace(rawID)
	if clean == "" {
		return ModelCatalogPreset{}, false
	}
	lower := strings.ToLower(clean)
	for _, item := range builtinModelCatalog {
		if strings.ToLower(item.Model) == lower {
			return item, true
		}
	}
	// Strip vendor namespace prefix like "openai/gpt-4.1" or "anthropic/claude-sonnet-4-5"
	base := lower
	if idx := strings.LastIndex(base, "/"); idx >= 0 && idx+1 < len(base) {
		base = base[idx+1:]
	}
	for _, item := range builtinModelCatalog {
		if strings.ToLower(item.Model) == base {
			return item, true
		}
	}
	// Strip date snapshot suffix like "-2025-04-14" or "-20250929"
	stripped := dateSuffixPattern.ReplaceAllString(base, "")
	if stripped != base {
		for _, item := range builtinModelCatalog {
			if strings.ToLower(item.Model) == stripped {
				return item, true
			}
		}
	}
	// Common alias normalization on OpenRouter / SiliconFlow / Bailian
	switch stripped {
	case "deepseek-v3", "deepseek-v3-0324":
		return matchCatalogModel("deepseek-chat")
	case "deepseek-r1", "deepseek-r1-0528":
		return matchCatalogModel("deepseek-reasoner")
	}
	return ModelCatalogPreset{}, false
}

func (s *Server) modelPricingCatalog(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() && i.Role != "finance" && i.Role != "pricing" {
		return denied
	}
	providerFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("provider")))
	items := BuiltinModelCatalog()
	if providerFilter != "" {
		filtered := make([]ModelCatalogPreset, 0, len(items))
		for _, item := range items {
			if strings.ToLower(item.Provider) == providerFilter {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}
	respond(w, http.StatusOK, map[string]any{"items": items, "fx_cny_per_usd": fxCNYPerUSD()})
	return nil
}
