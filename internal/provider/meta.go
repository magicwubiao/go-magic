package provider

import "github.com/magicwubiao/go-magic/pkg/catalog"

// MetaProvider implements the Meta Model API (Muse Spark) using OpenAI-compatible format.
// API docs: https://ai.developer.meta.com/docs/overview
// Endpoint: https://api.meta.ai/v1/chat/completions (Bearer auth, MODEL_API_KEY)
// Models: muse-wonder, muse-spark-1.3, muse-ember-1.0 (1M context; multimodal reasoning,
// parallel tool calling, streamed tool-call arguments, reasoning carried across turns).
// The authoritative model list lives in pkg/catalog — this is descriptive only.
type MetaProvider struct {
	*OpenAICompatibleProvider
}

// NewMetaProvider creates a new Meta Model API provider
func NewMetaProvider(apiKey, baseURL, model string) *MetaProvider {
	if model == "" {
		model = catalog.DefaultModel("meta")
	}
	if baseURL == "" {
		baseURL = catalog.BaseURL("meta")
	}
	return &MetaProvider{
		OpenAICompatibleProvider: NewOpenAICompatibleProviderWithDefaults("meta", apiKey, baseURL, model),
	}
}

func (p *MetaProvider) Name() string {
	return "meta"
}

// GetCapabilities returns the capabilities of the Meta Model API.
// Muse Spark accepts text, image, video and PDF understanding; streaming and
// (parallel) tool calling are supported through the OpenAI-compatible surface.
func (p *MetaProvider) GetCapabilities() *Capabilities {
	return &Capabilities{
		ToolCalling:    true,
		Streaming:      true,
		StreamingTools: true,
		MultiModal:     true,
		Vision:         true,
	}
}
