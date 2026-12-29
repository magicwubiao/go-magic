package tool

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// image_gen 的 quality 参数必须透传到 GPT Image 请求体，且显式值优先于
// 风格推导（style=photo 默认会填 high，显式 quality=low 不能被改回 high）。
func TestImageGenQualityParamForwardedToGPTImage(t *testing.T) {
	var lastBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/generations" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		lastBody = nil
		if err := json.NewDecoder(r.Body).Decode(&lastBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		io.WriteString(w, `{"data":[{"b64_json":"aGVsbG8="}]}`)
	}))
	defer srv.Close()

	tool := NewImageGenerationTool(&ImageGenConfig{
		Provider:        ProviderDALLE,
		APIKey:          "test-key",
		BaseURL:         srv.URL,
		OutputDirectory: "./generated_images",
		Timeout:         5 * time.Second,
	})
	ctx := WithWorkDir(context.Background(), t.TempDir())

	res, err := tool.Execute(ctx, map[string]any{
		"prompt":  "a cat",
		"style":   "photo",
		"quality": "low",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if lastBody["quality"] != "low" {
		t.Fatalf("request quality = %v, want low (explicit value must win over style default)", lastBody["quality"])
	}
	m := res.(map[string]any)
	if m["quality"] != "low" {
		t.Fatalf("result quality = %v, want low", m["quality"])
	}

	// 不传 quality 时仍沿用风格默认：photo → high
	if _, err := tool.Execute(ctx, map[string]any{"prompt": "a dog", "style": "photo"}); err != nil {
		t.Fatalf("Execute without quality: %v", err)
	}
	if lastBody["quality"] != "high" {
		t.Fatalf("default quality for photo = %v, want high", lastBody["quality"])
	}
}

func TestImageGenSchemaExposesQualityAndProviders(t *testing.T) {
	schema := NewImageGenerationTool(nil).Schema()
	props, _ := schema["properties"].(map[string]any)
	if _, ok := props["quality"]; !ok {
		t.Fatal("image_gen schema missing quality property")
	}
	desc, _ := props["provider"].(map[string]any)
	enum, _ := desc["enum"].([]string)
	joined := strings.Join(enum, ",")
	for _, want := range []string{"dall-e", "stable-diffusion", "together", "minimax"} {
		if !strings.Contains(joined, want) {
			t.Errorf("provider enum %q missing %q", joined, want)
		}
	}
}

// video_generate 的工具描述曾自相矛盾（一边说 Kling/MiniMax 必须公网 URL，
// 一边 image_path 又写"所有内置后端都接受本地文件"）。实现早已全部支持内联，
// 描述必须一致，否则模型会拒绝处理本地首帧图。
func TestVideoGenDescriptionMatchesLocalImageSupport(t *testing.T) {
	schema := NewVideoGenerationTool(nil).Schema()
	// BaseTool 的 Description 通过 Schema() 不一定带出来，直接读工具描述字段。
	desc := NewVideoGenerationTool(nil).Description()
	if strings.Contains(desc, "need a public URL") {
		t.Fatalf("video_generate description still claims a public URL is required: %s", desc)
	}
	if !strings.Contains(desc, "accept a local first-frame") {
		t.Fatalf("video_generate description does not mention local first-frame support: %s", desc)
	}
	props, _ := schema["properties"].(map[string]any)
	imgPath, _ := props["image_path"].(map[string]any)
	if s, _ := imgPath["description"].(string); strings.Contains(s, "reject it with a hint") {
		t.Fatalf("image_path description still mentions rejecting local files: %s", s)
	}
}

// tts_available_voices 对 cosyvoice / minimax 这类注册表内置后端必须返回
// catalog 的默认音色与语言，而不是 voice 包回落出的 ["default"] / ["en"]。
func TestTTSAvailableVoicesProvidesCatalogDefaults(t *testing.T) {
	cases := []struct {
		provider  string
		wantVoice string
		wantLang  string
	}{
		{"cosyvoice", "longxiaochun_v2", "zh-CN"},
		{"minimax", "male-qn-qingse", "ja-JP"},
	}
	for _, c := range cases {
		res, err := NewTTSAvailableVoicesTool().Execute(context.Background(), map[string]any{
			"provider": c.provider,
			"language": "zh-CN",
		})
		if err != nil {
			t.Fatalf("%s: Execute: %v", c.provider, err)
		}
		m := res.(map[string]any)
		voices, _ := m["voices"].([]string)
		if len(voices) != 1 || voices[0] != c.wantVoice {
			t.Errorf("%s voices = %v, want [%s]", c.provider, voices, c.wantVoice)
		}
		langs, _ := m["supported_languages"].([]string)
		found := false
		for _, l := range langs {
			if l == c.wantLang {
				found = true
			}
		}
		if !found {
			t.Errorf("%s supported_languages = %v, want to include %s", c.provider, langs, c.wantLang)
		}
	}

	// provider 枚举必须包含这两家，否则 schema 校验会先拦掉调用
	schema := NewTTSAvailableVoicesTool().Schema()
	props, _ := schema["properties"].(map[string]any)
	prov, _ := props["provider"].(map[string]any)
	enum, _ := prov["enum"].([]string)
	joined := strings.Join(enum, ",")
	for _, want := range []string{"cosyvoice", "minimax"} {
		if !strings.Contains(joined, want) {
			t.Errorf("tts_available_voices provider enum %q missing %q", joined, want)
		}
	}
}
