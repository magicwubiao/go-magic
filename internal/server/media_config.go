package server

// media_config.go — 「媒体能力」设置页的服务端接口（图片 / 视频 / 语音）。
//
// 为什么要这个接口：image_gen / video_gen / voice 三段配置早就在 config.json 里
// （pkg/config、internal/voice 都有结构定义），工具也早就实现完了，但 Web UI
// 里**没有任何入口**，服务端也没有读写 API —— 用户想把图生起来只能手改
// magic home 下的 config.json。这才是"生图能不能用"的实际瓶颈。
//
// 三条设计约束：
//
//  1. **密钥只进不出**。GET 只返回是否已设置 + 掩码尾号，绝不回传明文；
//     PUT 里 api_key 字段**缺省 = 保持不变**，显式 "" = 清除。缺省即"不改"
//     是必须的：前端只改 provider 时不该被迫重填一遍 key。
//  2. **保存即生效**。写盘后立刻把新配置注入已注册的工具实例并重置可用性探测
//     缓存；否则用户填完 key 回到对话页，工具清单还是旧的（"填了没用"）。
//  3. **校验在服务端**。provider 必须是已注册的后端；视频时长/画幅/分辨率按
//     厂商共同支持的范围钳制。这些值最终会拼进厂商请求，前端校验只是体验，
//     服务端不校验就等于没有。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/magicwubiao/go-magic/internal/tool"
	"github.com/magicwubiao/go-magic/internal/voice"
	appconfig "github.com/magicwubiao/go-magic/pkg/config"
)

// 环境变量是 config.json 的**覆盖层**：部署时改一份 env 就能切后端。
// 面板必须把这件事说清楚，否则"我改了没生效"会被当成 bug 反复排查。
var mediaEnvKeys = map[string][]string{
	"image_gen": {"IMAGE_GEN_API_KEY", "IMAGE_GEN_PROVIDER", "IMAGE_GEN_BASE_URL", "IMAGE_GEN_OUTPUT_DIR"},
	"video_gen": {"VIDEO_GEN_API_KEY", "VIDEO_GEN_PROVIDER", "VIDEO_GEN_BASE_URL", "VIDEO_GEN_MODEL", "VIDEO_GEN_OUTPUT_DIR"},
	"voice":     {"VOICE_API_KEY", "MINIMAX_API_KEY", "MINIMAX_GROUP_ID", "DASHSCOPE_API_KEY"},
}

// builtinVoiceProviders 是 voice.Manager 内置的 provider（不含插件贡献的）。
// 与 internal/voice 的 registerDefaultProviders 保持一致。
var builtinVoiceProviders = []string{"openai", "elevenlabs", "azure", "google"}

type mediaConfigPatch struct {
	ImageGen *imageGenPatch `json:"image_gen"`
	VideoGen *videoGenPatch `json:"video_gen"`
	Voice    *voicePatch    `json:"voice"`
}

// 指针字段 = "请求里带了这一项才改"。JSON 里缺省与显式空串必须区分开。
type imageGenPatch struct {
	APIKey          *string `json:"api_key"`
	Provider        *string `json:"provider"`
	BaseURL         *string `json:"base_url"`
	Model           *string `json:"model"`
	DefaultSize     *string `json:"default_size"`
	DefaultStyle    *string `json:"default_style"`
	OutputDirectory *string `json:"output_dir"`
}

type videoGenPatch struct {
	APIKey            *string `json:"api_key"`
	Provider          *string `json:"provider"`
	BaseURL           *string `json:"base_url"`
	Model             *string `json:"model"`
	DefaultDuration   *int    `json:"default_duration"`
	DefaultRatio      *string `json:"default_ratio"`
	DefaultResolution *string `json:"default_resolution"`
	OutputDirectory   *string `json:"output_dir"`
}

type voicePatch struct {
	APIKey   *string  `json:"api_key"`
	Provider *string  `json:"provider"`
	Model    *string  `json:"model"`
	Voice    *string  `json:"voice"`
	Language *string  `json:"language"`
	APIURL   *string  `json:"api_url"`
	Region   *string  `json:"region"`
	Speed    *float64 `json:"speed"`
	Pitch    *float64 `json:"pitch"`
	// GroupID 是 MiniMax 语音接口的必填账号组 ID，写入 providers.minimax。
	// 其余厂商忽略此字段。
	GroupID *string `json:"group_id"`
}

// handleMediaConfig 处理 GET / PUT / DELETE /api/media/config。
func (s *Server) handleMediaConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		jsonResponse(w, s.mediaConfigSnapshot())
	case http.MethodPut, http.MethodPost:
		s.handleMediaConfigUpdate(w, r)
	case http.MethodDelete:
		s.handleMediaConfigReset(w, r)
	default:
		jsonError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleMediaConfigReset 处理 DELETE /api/media/config?section=image|video|voice|all。
//
// 为什么需要独立接口而不是"PUT 一堆空串"：清空是整段语义，PUT 是逐字段补丁，
// 后者清不掉 voice.providers 里的分厂商凭据（minimax 的 group_id 等），
// 也容易因为漏字段留下半套配置。这里直接把整段换成零值，路径与 PUT 一致：
// 落盘 → 热应用 → 回快照。
//
// 注意：环境变量（IMAGE_GEN_API_KEY 等）不在配置里，清不掉；前端确认框会
// 明确提示这一点，否则用户会以为"清了还在能用"是 bug。
func (s *Server) handleMediaConfigReset(w http.ResponseWriter, r *http.Request) {
	section := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("section")))
	switch section {
	case "image", "video", "voice", "all":
	case "":
		jsonError(w, http.StatusBadRequest, "missing section (image, video, voice or all)")
		return
	default:
		jsonError(w, http.StatusBadRequest, fmt.Sprintf("unknown section %q (image, video, voice or all)", section))
		return
	}

	s.acquireServerMu("handleMediaConfigReset")
	s.lockCfgForWrite() // copy-on-write：改的是私有副本

	if s.cfg == nil {
		s.cfg = &appconfig.Config{}
	}
	if section == "image" || section == "all" {
		s.cfg.ImageGen = &appconfig.ImageGenConfig{}
	}
	if section == "video" || section == "all" {
		s.cfg.VideoGen = &appconfig.VideoGenConfig{}
	}
	if section == "voice" || section == "all" {
		// speed 留 1.0：0 会被各 TTS 后端当成"更快/异常"，而这不是用户想要的清除效果。
		s.cfg.Voice = &voice.VoiceConfig{Speed: 1}
	}

	err := s.persistConfig(true)
	s.unlockCfgForWrite()
	s.releaseServerMu()

	if err != nil {
		jsonError(w, http.StatusInternalServerError, "failed to save config: "+err.Error())
		return
	}

	s.hotApplyMediaConfig()
	jsonResponse(w, s.mediaConfigSnapshot())
}

// mediaConfigSnapshot 组装当前配置（密钥已脱敏）。
func (s *Server) mediaConfigSnapshot() map[string]interface{} {
	cfg := s.cfgSnapshot()

	var voiceCfg *voice.VoiceConfig
	if cfg != nil {
		voiceCfg = cfg.Voice
	}

	return map[string]interface{}{
		"config_path": s.mediaConfigPath(),
		"image_gen":   s.imageGenSnapshot(cfg),
		"video_gen":   s.videoGenSnapshot(cfg),
		"voice":       s.voiceSnapshot(voiceCfg),
	}
}

func (s *Server) magicHomeOr() string {
	home := s.magicHome
	if home == "" {
		home = appconfig.GetMagicHome()
	}
	return home
}

func (s *Server) mediaConfigPath() string {
	home := s.magicHomeOr()
	if home == "" {
		return ""
	}
	return home + string(os.PathSeparator) + "config.json"
}

// providerEntry 组装一个 provider 条目：运行态字段 + catalog 静态元信息。
//
// 两段信息必须一起下发。前端要同时回答"这家现在能不能用"（available）和
// "这家是什么、去哪儿拿 key、支持哪些画幅"（catalog）；拆成两个接口拿会让
// 下拉列表在切换瞬间闪一次空标签，也让"哪个 provider 该配哪个 key"变成前端猜测。
func providerEntry(kind tool.MediaKind, name string, runtime map[string]interface{}) map[string]interface{} {
	if runtime == nil {
		runtime = map[string]interface{}{}
	}
	runtime["name"] = name

	info, ok := tool.ProviderInfo(kind, name)
	if !ok {
		// 插件贡献的后端没有静态元信息：前端按 name 原样显示，不硬凑标签。
		return runtime
	}
	runtime["label"] = info.Label
	runtime["default_model"] = info.DefaultModel
	runtime["models"] = info.Models
	runtime["default_base_url"] = info.DefaultBaseURL
	runtime["console_url"] = info.ConsoleURL
	runtime["docs_url"] = info.DocsURL
	runtime["key_hint"] = info.KeyHint
	runtime["capabilities"] = info.Capabilities
	runtime["ratios"] = info.Ratios
	runtime["resolutions"] = info.Resolutions
	runtime["min_duration"] = info.MinDuration
	runtime["max_duration"] = info.MaxDuration
	runtime["default_voice"] = info.DefaultVoice
	// 只在这家确实"随语言变"时才下发：前端的音色预填要据此退化成纯占位提示。
	if info.VoiceFollowsLanguage {
		runtime["voice_follows_language"] = true
	}
	runtime["notes"] = info.Notes
	return runtime
}

func (s *Server) imageGenSnapshot(appCfg *appconfig.Config) map[string]interface{} {
	var c *appconfig.ImageGenConfig
	if appCfg != nil {
		c = appCfg.ImageGen
	}
	provider := string(tool.ProviderDALLE)
	apiKey, baseURL, model, size, style, outDir := "", "", "", "", "", ""
	if c != nil {
		if strings.TrimSpace(c.Provider) != "" {
			provider = c.Provider
		}
		apiKey, baseURL, model = c.APIKey, c.BaseURL, c.Model
		size, style, outDir = c.DefaultSize, c.DefaultStyle, c.OutputDirectory
	}

	// 用工具本身的实际配置算"是否可用"，而不是只看 key：插件后端不需要 key，
	// 面板必须能显示"没有 key 但可用"这种合法状态。
	toolCfg := tool.ImageGenConfigFrom(appCfg)
	available := tool.NewImageGenerationTool(toolCfg).Available()

	providers := make([]map[string]interface{}, 0)
	for _, name := range tool.RegisteredImageProviders() {
		backend, ok := tool.LookupImageBackend(name)
		if !ok {
			continue
		}
		providers = append(providers, providerEntry(tool.MediaKindImage, name, map[string]interface{}{
			"available": backend.Available(toolCfg),
			"editable":  isImageEditor(name),
			"builtin":   isBuiltinImageProvider(name),
		}))
	}

	return map[string]interface{}{
		"provider":      provider,
		"api_key_set":   apiKey != "",
		"api_key_hint":  maskSecret(apiKey),
		"base_url":      baseURL,
		"model":         model,
		"default_size":  size,
		"default_style": style,
		"output_dir":    outDir,
		"providers":     providers,
		"available":     available,
		"env_overrides": setEnvKeys("image_gen"),
	}
}

func (s *Server) videoGenSnapshot(appCfg *appconfig.Config) map[string]interface{} {
	var c *appconfig.VideoGenConfig
	if appCfg != nil {
		c = appCfg.VideoGen
	}
	provider := string(tool.ProviderDashScope)
	apiKey, baseURL, model, ratio, resolution, outDir := "", "", "", "", "", ""
	duration := 0
	if c != nil {
		if strings.TrimSpace(c.Provider) != "" {
			provider = c.Provider
		}
		apiKey, baseURL, model = c.APIKey, c.BaseURL, c.Model
		ratio, resolution, outDir = c.DefaultRatio, c.DefaultResolution, c.OutputDirectory
		duration = c.DefaultDuration
	}

	toolCfg := tool.VideoGenConfigFrom(appCfg)
	available := tool.NewVideoGenerationTool(toolCfg).Available()

	providers := make([]map[string]interface{}, 0)
	for _, name := range tool.RegisteredVideoProviders() {
		backend, ok := tool.LookupVideoBackend(name)
		if !ok {
			continue
		}
		providers = append(providers, providerEntry(tool.MediaKindVideo, name, map[string]interface{}{
			"available": backend.Available(toolCfg),
			"builtin":   isBuiltinVideoProvider(name),
		}))
	}

	return map[string]interface{}{
		"provider":           provider,
		"api_key_set":        apiKey != "",
		"api_key_hint":       maskSecret(apiKey),
		"base_url":           baseURL,
		"model":              model,
		"default_duration":   duration,
		"default_ratio":      ratio,
		"default_resolution": resolution,
		"output_dir":         outDir,
		"providers":          providers,
		"available":          available,
		"env_overrides":      setEnvKeys("video_gen"),
	}
}

func (s *Server) voiceSnapshot(c *voice.VoiceConfig) map[string]interface{} {
	// 与 TTS/ASR 工具的缺省一致：没写 voice 段时生效的是 openai，
	// 面板要显示"实际会用的那个"，否则用户看到空下拉不知道该不该动。
	provider, model, voiceName, language, apiKey, apiURL, region := "openai", "", "", "", "", "", ""
	speed, pitch := 0.0, 0.0
	if c != nil {
		if strings.TrimSpace(c.Provider) != "" {
			provider = c.Provider
		}
		model, voiceName, language = c.Model, c.Voice, c.Language
		apiKey, apiURL, region = c.APIKey, c.APIURL, c.Region
		speed, pitch = c.Speed, c.Pitch
	}

	providers := make([]map[string]interface{}, 0, len(builtinVoiceProviders))
	available := false
	// 配置可能比代码旧：内置的本地 whisper CLI 已移除，但文件里还留着
	// "provider": "whisper"。面板要显示**实际会用的那一家**（manager 已回落到
	// 默认厂商），否则下拉停在一个不存在的选项上，用户一保存又把它写回去。
	// 模型/音色一并清空：它们属于被移除的那家，留着只会让新厂商的占位失效。
	if !oneOf(provider, builtinVoiceProviders...) && !oneOf(provider, tool.RegisteredSpeechProviders()...) {
		provider, model, voiceName = "openai", "", ""
	}
	for _, name := range builtinVoiceProviders {
		ok := voiceProviderConfigured(c, name)
		if ok {
			available = true
		}
		entry := providerEntry(tool.MediaKindSpeech, name, map[string]interface{}{
			"available":    ok,
			"builtin":      true,
			"supports_tts": true,
			"supports_asr": name != "elevenlabs",
		})
		// azure / google 没有单一默认音色：按保存的 language 算出"留空实际会用
		// 哪个"给前端当提示。catalog 里不能写死一个值——用户 language 填 en 却
		// 在占位里看到中文音色，就是这种"固定值"写法造成的。
		if v := voice.DefaultVoiceForLanguage(name, language); v != "" {
			entry["default_voice"] = v
		}
		providers = append(providers, entry)
	}
	// 插件贡献的语音后端：内核不知道它有哪些声音，但要出现在列表里，
	// 否则用户在设置页看不到自己装的能力。
	pluginCfg := tool.LoadVoiceConfig()
	for _, name := range tool.RegisteredSpeechProviders() {
		hasTTS, hasASR := tool.SpeechCapability(name)
		backend, ok := tool.LookupSpeechBackend(name)
		if !ok {
			continue
		}
		avail := backend.Available(pluginCfg)
		if avail {
			available = true
		}
		providers = append(providers, providerEntry(tool.MediaKindSpeech, name, map[string]interface{}{
			"available":    avail,
			"builtin":      false,
			"supports_tts": hasTTS,
			"supports_asr": hasASR,
		}))
	}

	return map[string]interface{}{
		"provider":      provider,
		"model":         model,
		"voice":         voiceName,
		"language":      language,
		"api_key_set":   apiKey != "",
		"api_key_hint":  maskSecret(apiKey),
		"api_url":       apiURL,
		"region":        region,
		"group_id":      voiceGroupID(c),
		"speed":         speed,
		"pitch":         pitch,
		"providers":     providers,
		"available":     available,
		"env_overrides": setEnvKeys("voice"),
	}
}

// voiceGroupID 取 MiniMax 的账号组 ID（当前唯一需要它的厂商）。
// GroupId 不算秘密——它随每个请求的 URL 明文传输，这里不掩码。
func voiceGroupID(c *voice.VoiceConfig) string {
	if c == nil {
		return ""
	}
	if pc, ok := c.Providers["minimax"]; ok {
		return strings.TrimSpace(pc.GroupID)
	}
	return ""
}

// handleMediaConfigUpdate 处理 PUT：校验 → 落盘 → 热应用。
func (s *Server) handleMediaConfigUpdate(w http.ResponseWriter, r *http.Request) {
	var patch mediaConfigPatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&patch); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}

	// 厂商相关的档位校验（时长/画幅/分辨率）必须拿到"补丁合并后的最终配置"
	// 才能按 provider 判定，所以放在应用补丁之后（见 validateMediaSettings）。

	s.acquireServerMu("handleMediaConfigUpdate")
	s.lockCfgForWrite() // copy-on-write：下面原地改的是私有副本

	if s.cfg.ImageGen == nil {
		s.cfg.ImageGen = &appconfig.ImageGenConfig{}
	}
	if s.cfg.VideoGen == nil {
		s.cfg.VideoGen = &appconfig.VideoGenConfig{}
	}
	if s.cfg.Voice == nil {
		s.cfg.Voice = voice.DefaultVoiceConfig()
	}
	applyImageGenPatch(s.cfg.ImageGen, patch.ImageGen)
	applyVideoGenPatch(s.cfg.VideoGen, patch.VideoGen)
	applyVoicePatch(s.cfg.Voice, patch.Voice)

	// 校验失败时私有副本直接丢弃（不落盘、不热应用），效果等同改前拦截。
	if err := validateMediaSettings(s.cfg.ImageGen, s.cfg.VideoGen, s.cfg.Voice); err != nil {
		s.unlockCfgForWrite()
		s.releaseServerMu()
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}

	err := s.persistConfig(true)
	s.unlockCfgForWrite()
	s.releaseServerMu()

	if err != nil {
		jsonError(w, http.StatusInternalServerError, "failed to save config: "+err.Error())
		return
	}

	// 保存即生效：把新配置注入已注册的工具实例，并让"读一次就缓存"的
	// 可用性探测重新计算（语音段就是这种缓存）。
	s.hotApplyMediaConfig()

	jsonResponse(w, s.mediaConfigSnapshot())
}

// hotApplyMediaConfig 把磁盘上的媒体配置注入正在运行的工具实例。
//
// 工具实例在启动时各持一份配置副本（NewImageGenerationTool(cfg)），只改
// s.cfg 不会影响它们 —— 这是"面板里改了、对话里还是旧后端"的根因。
func (s *Server) hotApplyMediaConfig() {
	// 用内存里的配置组装，不重新读盘：server 的 magicHome 可能与
	// config.Load() 解析出的目录不同（可由启动参数指定），读盘会拿到
	// 另一份配置，表现为"保存成功但工具还是旧后端"。
	cfg := s.cfgSnapshot()
	imgCfg := tool.ImageGenConfigFrom(cfg)
	vidCfg := tool.VideoGenConfigFrom(cfg)

	if s.toolReg != nil {
		if t, err := s.toolReg.Get("image_gen"); err == nil {
			if it, ok := t.(*tool.ImageGenerationTool); ok {
				it.SetConfig(imgCfg)
			}
		}
		if t, err := s.toolReg.Get("image_edit"); err == nil {
			if it, ok := t.(*tool.ImageEditTool); ok {
				it.SetConfig(imgCfg)
			}
		}
		if t, err := s.toolReg.Get("video_generate"); err == nil {
			if it, ok := t.(*tool.VideoGenerationTool); ok {
				it.SetConfig(vidCfg)
			}
		}
	}
	// TTS/ASR 每次 Execute 都从配置读 voice 段，不需要注入；但可用性判定
	// 用了 sync.Once 缓存，必须重置，否则设置页保存后工具清单不变。
	tool.ResetEnvProbes()
}

// validateMediaSettings 校验补丁合并后的最终媒体配置。
//
// 之所以校验"合并结果"而不是请求补丁：时长/画幅/分辨率的合法档位因厂商而异
// （minimax 是 768p/2k，runway 时长只有 5/10 秒），而补丁可以只改分辨率不改
// provider——此时合法档位要按"最终生效的 provider"（可能是配置里已有的那个）
// 判定，只有合并后的配置才拿得到这个信息。
func validateMediaSettings(img *appconfig.ImageGenConfig, vid *appconfig.VideoGenConfig, vc *voice.VoiceConfig) error {
	if img != nil {
		if name := strings.TrimSpace(img.Provider); name != "" {
			if _, ok := tool.LookupImageBackend(name); !ok {
				return fmt.Errorf("unknown image provider %q (available: %s)",
					name, strings.Join(tool.RegisteredImageProviders(), ", "))
			}
		}
	}
	if vid != nil {
		name := strings.TrimSpace(vid.Provider)
		if name != "" {
			if _, ok := tool.LookupVideoBackend(name); !ok {
				return fmt.Errorf("unknown video provider %q (available: %s)",
					name, strings.Join(tool.RegisteredVideoProviders(), ", "))
			}
		}
		if err := validateVideoDefaults(name, vid); err != nil {
			return err
		}
	}
	if vc != nil {
		if name := strings.TrimSpace(vc.Provider); name != "" && !oneOf(name, builtinVoiceProviders...) {
			if _, ok := tool.LookupSpeechBackend(name); !ok {
				return fmt.Errorf("unknown voice provider %q (builtin: %s)",
					name, strings.Join(builtinVoiceProviders, ", "))
			}
		}
		if v := vc.Speed; v != 0 && (v < 0.5 || v > 2.0) {
			return fmt.Errorf("voice speed must be between 0.5 and 2.0, got %v", v)
		}
		if v := vc.Pitch; v < -20 || v > 20 {
			return fmt.Errorf("voice pitch must be between -20 and 20, got %v", v)
		}
	}
	return nil
}

// validateVideoDefaults 按厂商目录校验视频默认档位。
// provider 没登记进目录（如走了自定义后端）时回落到旧的通用白名单；
// 0 值一律放行（表示"用后端默认"）。
func validateVideoDefaults(provider string, vid *appconfig.VideoGenConfig) error {
	info, known := tool.ProviderInfo(tool.MediaKindVideo, provider)
	if d := vid.DefaultDuration; d != 0 {
		// 0 = 用后端默认；非 0 按厂商的时长区间钳（runway/minimax 只有 5~10 秒）。
		min, max := 3, 15
		if known && info.MinDuration > 0 && info.MaxDuration >= info.MinDuration {
			min, max = info.MinDuration, info.MaxDuration
		}
		if d < min || d > max {
			return fmt.Errorf("default_duration must be 0 (provider default) or between %d and %d seconds for %s, got %d",
				min, max, provider, d)
		}
	}
	if r := strings.TrimSpace(vid.DefaultRatio); r != "" {
		allowed := []string{"16:9", "9:16", "1:1"}
		if known && len(info.Ratios) > 0 {
			allowed = info.Ratios
		}
		if !containsFold(allowed, r) {
			return fmt.Errorf("default_ratio for %s must be one of %s, got %q",
				provider, strings.Join(allowed, ", "), r)
		}
	}
	if v := strings.TrimSpace(vid.DefaultResolution); v != "" {
		allowed := []string{"480p", "720p", "1080p"}
		if known && len(info.Resolutions) > 0 {
			allowed = info.Resolutions
		}
		if !containsFold(allowed, v) {
			return fmt.Errorf("default_resolution for %s must be one of %s, got %q",
				provider, strings.Join(allowed, ", "), v)
		}
	}
	return nil
}

// containsFold 大小写不敏感的档位匹配（目录里存小写，历史配置可能是 "2K"）。
func containsFold(candidates []string, v string) bool {
	for _, c := range candidates {
		if strings.EqualFold(c, v) {
			return true
		}
	}
	return false
}

// ---- 应用补丁（只改请求里出现的字段） ----

func applyImageGenPatch(c *appconfig.ImageGenConfig, p *imageGenPatch) {
	if c == nil || p == nil {
		return
	}
	if p.APIKey != nil {
		c.APIKey = strings.TrimSpace(*p.APIKey)
	}
	if p.Provider != nil {
		c.Provider = strings.TrimSpace(*p.Provider)
	}
	if p.BaseURL != nil {
		c.BaseURL = strings.TrimSpace(*p.BaseURL)
	}
	if p.Model != nil {
		c.Model = strings.TrimSpace(*p.Model)
	}
	if p.DefaultSize != nil {
		c.DefaultSize = strings.TrimSpace(*p.DefaultSize)
	}
	if p.DefaultStyle != nil {
		c.DefaultStyle = strings.TrimSpace(*p.DefaultStyle)
	}
	if p.OutputDirectory != nil {
		c.OutputDirectory = strings.TrimSpace(*p.OutputDirectory)
	}
}

func applyVideoGenPatch(c *appconfig.VideoGenConfig, p *videoGenPatch) {
	if c == nil || p == nil {
		return
	}
	if p.APIKey != nil {
		c.APIKey = strings.TrimSpace(*p.APIKey)
	}
	if p.Provider != nil {
		c.Provider = strings.TrimSpace(*p.Provider)
	}
	if p.BaseURL != nil {
		c.BaseURL = strings.TrimSpace(*p.BaseURL)
	}
	if p.Model != nil {
		c.Model = strings.TrimSpace(*p.Model)
	}
	if p.DefaultDuration != nil {
		c.DefaultDuration = *p.DefaultDuration
	}
	if p.DefaultRatio != nil {
		c.DefaultRatio = strings.TrimSpace(*p.DefaultRatio)
	}
	if p.DefaultResolution != nil {
		c.DefaultResolution = strings.TrimSpace(*p.DefaultResolution)
	}
	if p.OutputDirectory != nil {
		c.OutputDirectory = strings.TrimSpace(*p.OutputDirectory)
	}
}

func applyVoicePatch(c *voice.VoiceConfig, p *voicePatch) {
	if c == nil || p == nil {
		return
	}
	if p.APIKey != nil {
		c.APIKey = strings.TrimSpace(*p.APIKey)
	}
	if p.Provider != nil {
		c.Provider = strings.TrimSpace(*p.Provider)
	}
	if p.Model != nil {
		c.Model = strings.TrimSpace(*p.Model)
	}
	if p.Voice != nil {
		c.Voice = strings.TrimSpace(*p.Voice)
	}
	if p.Language != nil {
		c.Language = strings.TrimSpace(*p.Language)
	}
	if p.APIURL != nil {
		c.APIURL = strings.TrimSpace(*p.APIURL)
	}
	if p.Region != nil {
		c.Region = strings.TrimSpace(*p.Region)
	}
	if p.Speed != nil {
		c.Speed = *p.Speed
	}
	if p.Pitch != nil {
		c.Pitch = *p.Pitch
	}
	if p.GroupID != nil {
		// MiniMax 的 GroupId 存进按厂商的凭据段：显式 "" = 清除，缺省 = 不动
		// （与顶层 api_key 同一条约定）。
		if c.Providers == nil {
			c.Providers = make(map[string]voice.ProviderCredentials)
		}
		pc := c.Providers["minimax"]
		pc.GroupID = strings.TrimSpace(*p.GroupID)
		c.Providers["minimax"] = pc
	}
}

// ---- 小工具 ----

// maskSecret 只暴露尾号：面板需要"看起来配了没有"，但明文 key 绝不出后端。
// 太短的 key 直接全遮，避免把 4 位以内的秘密原样吐出来。
func maskSecret(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= 8 {
		return strings.Repeat("•", 8)
	}
	return "••••" + string(r[len(r)-4:])
}

// setEnvKeys 返回当前真正设置过的环境变量名。
func setEnvKeys(section string) []string {
	keys := mediaEnvKeys[section]
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok && strings.TrimSpace(v) != "" {
			out = append(out, k)
		}
	}
	return out
}

func oneOf(v string, candidates ...string) bool {
	for _, c := range candidates {
		if v == c {
			return true
		}
	}
	return false
}

// isImageEditor 报告某个图片 provider 是否支持编辑（决定 image_edit 能不能用）。
func isImageEditor(name string) bool {
	_, editor, ok := tool.LookupImageEditor(name)
	return ok && editor != nil
}

func isBuiltinImageProvider(name string) bool {
	return oneOf(name, string(tool.ProviderDALLE), string(tool.ProviderStableDiffusion),
		string(tool.ProviderMidjourney), string(tool.ProviderTogether))
}

func isBuiltinVideoProvider(name string) bool {
	return oneOf(name, string(tool.ProviderDashScope), string(tool.ProviderVolcengine))
}

// voiceProviderConfigured 判断某个内置 voice provider 是否配好了凭据。
// 与 voice.Manager.getProviderAPIKey 同一条优先链：provider 专属凭据 > 顶层 key。
func voiceProviderConfigured(c *voice.VoiceConfig, name string) bool {
	if c == nil {
		return false
	}
	if creds, ok := c.Providers[name]; ok && strings.TrimSpace(creds.APIKey) != "" {
		return true
	}
	if strings.TrimSpace(c.APIKey) != "" {
		return true
	}
	return false
}

// ---- 试运行（POST /api/media/test） ----
//
// 配置页只能"填"，能不能用要到对话里碰运气才知道——这是本页最大的体验缺口。
// 试运行用**已保存**的配置真实调用一次图片生成 / 语音合成 / 视频生成，产出一个小样文件，
// 前端拿路径换 read 票据后内嵌预览/试听/播放。
//
// 视频一次要 1~5 分钟且按次计费：不自动发起，只在用户点击"试运行"时触发，
// 且超时单独放宽（见 mediaVideoTestTimeout）。
//
// 前端在点试运行前会先保存未保存的改动，所以"页面上看到的"就是"试的"。

// mediaTestTimeout 覆盖图片生成工具自身的 120s 超时并留出落盘余量。
const mediaTestTimeout = 3 * time.Minute

// mediaVideoTestTimeout 覆盖视频生成轮询 + 下载落盘。
// 视频轮询（pollUntilDone）本身没有独立超时、完全依赖 ctx 截止时间，
// 这里要留出常见厂商 1~5 分钟出片 + 下载的余量；超时由 handler 明确回报。
const mediaVideoTestTimeout = 10 * time.Minute

func (s *Server) handleMediaTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		jsonError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Section string `json:"section"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}

	timeout := mediaTestTimeout
	if req.Section == "video" {
		// 视频生成以分钟计：单独放宽超时（见 mediaVideoTestTimeout）
		timeout = mediaVideoTestTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	// 工作目录注入 magicHome：工具的路径沙箱（resolvePath）以它为边界，
	// 小样文件落 <magicHome>/test_media/，既不污染会话工作区，也能被
	// /api/fs/sign 的 read 票据覆盖到。
	ctx = tool.WithWorkDir(ctx, s.magicHomeOr())

	switch req.Section {
	case "image":
		s.runMediaImageTest(ctx, w)
	case "video":
		s.runMediaVideoTest(ctx, w)
	case "voice":
		s.runMediaVoiceTest(ctx, w)
	default:
		jsonError(w, http.StatusBadRequest, "section must be \"image\", \"video\" or \"voice\"")
	}
}

// runMediaImageTest 用当前 image_gen 配置真实生成一张测试图。
func (s *Server) runMediaImageTest(ctx context.Context, w http.ResponseWriter) {
	imgCfg := tool.ImageGenConfigFrom(s.cfgSnapshot())
	t := tool.NewImageGenerationTool(imgCfg)
	outPath := filepath.Join(s.magicHomeOr(), "test_media",
		fmt.Sprintf("image_test_%d.png", time.Now().Unix()))

	res, err := t.Execute(ctx, map[string]interface{}{
		"prompt":      "a single colorful hot air balloon floating over green hills, clear blue sky, bright daylight",
		"count":       1,
		"output_path": outPath,
	})
	if err != nil {
		jsonError(w, http.StatusBadGateway, err.Error())
		return
	}
	m, ok := res.(map[string]interface{})
	if !ok {
		jsonError(w, http.StatusInternalServerError, "unexpected tool result")
		return
	}
	if st, _ := m["status"].(string); st == "not_configured" {
		jsonResponse(w, map[string]interface{}{
			"status":             "not_configured",
			"message":            m["message"],
			"configuration_help": m["configuration_help"],
		})
		return
	}
	images, _ := m["images"].([]string)
	if len(images) == 0 {
		jsonError(w, http.StatusBadGateway, "provider returned no image")
		return
	}
	jsonResponse(w, map[string]interface{}{
		"status":    "success",
		"file_path": images[0],
		"mime":      mimeOfMediaPath(images[0]),
		"provider":  m["provider"],
	})
}

// runMediaVoiceTest 用当前 voice 配置真实合成一句测试语音。
func (s *Server) runMediaVoiceTest(ctx context.Context, w http.ResponseWriter) {
	t := tool.NewTTSTool()
	outPath := filepath.Join(s.magicHomeOr(), "test_media",
		fmt.Sprintf("voice_test_%d.mp3", time.Now().Unix()))

	res, err := t.Execute(ctx, map[string]interface{}{
		"text":        "你好，这是一条测试语音。Hello, this is a voice test.",
		"output_path": outPath,
	})
	if err != nil {
		jsonError(w, http.StatusBadGateway, err.Error())
		return
	}
	m, ok := res.(map[string]interface{})
	if !ok {
		jsonError(w, http.StatusInternalServerError, "unexpected tool result")
		return
	}
	if st, _ := m["status"].(string); st == "not_configured" {
		jsonResponse(w, map[string]interface{}{
			"status":             "not_configured",
			"message":            m["message"],
			"configuration_help": m["configuration_help"],
		})
		return
	}
	fp, _ := m["output_path"].(string)
	if fp == "" {
		jsonError(w, http.StatusBadGateway, "provider returned no audio file")
		return
	}
	jsonResponse(w, map[string]interface{}{
		"status":    "success",
		"file_path": fp,
		"mime":      mimeOfMediaPath(fp),
		"provider":  m["provider"],
		"duration":  m["duration_sec"],
		"format":    m["format"],
	})
}

// runMediaVideoTest 用当前 video_gen 配置真实生成一段测试短视频。
// 这是计费请求且耗时以分钟计，只在用户点击"试运行"时触发。
func (s *Server) runMediaVideoTest(ctx context.Context, w http.ResponseWriter) {
	vidCfg := tool.VideoGenConfigFrom(s.cfgSnapshot())
	t := tool.NewVideoGenerationTool(vidCfg)
	outPath := filepath.Join(s.magicHomeOr(), "test_media",
		fmt.Sprintf("video_test_%d.mp4", time.Now().Unix()))

	res, err := t.Execute(ctx, map[string]interface{}{
		"prompt":      "a colorful hot air balloon floating over green hills under a clear blue sky, smooth camera movement",
		"output_path": outPath,
	})
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			jsonError(w, http.StatusGatewayTimeout, "video generation timed out; the provider may still be processing, please try again later")
			return
		}
		jsonError(w, http.StatusBadGateway, err.Error())
		return
	}
	m, ok := res.(map[string]interface{})
	if !ok {
		jsonError(w, http.StatusInternalServerError, "unexpected tool result")
		return
	}
	if st, _ := m["status"].(string); st == "not_configured" {
		jsonResponse(w, map[string]interface{}{
			"status":             "not_configured",
			"message":            m["message"],
			"configuration_help": m["configuration_help"],
		})
		return
	}
	fp, _ := m["video_path"].(string)
	if fp == "" {
		jsonError(w, http.StatusBadGateway, "provider returned no video file")
		return
	}
	jsonResponse(w, map[string]interface{}{
		"status":    "success",
		"file_path": fp,
		"mime":      mimeOfMediaPath(fp),
		"provider":  m["provider"],
		"duration":  m["duration"],
		"format":    strings.TrimPrefix(strings.ToLower(filepath.Ext(fp)), "."),
	})
}

// mimeOfMediaPath 按扩展名给出预览用的 MIME；未知扩展名交给浏览器嗅探
// （票据应答本身带 nosniff，不会把内容当文档渲染）。
func mimeOfMediaPath(p string) string {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".mp4":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".mov":
		return "video/quicktime"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".ogg":
		return "audio/ogg"
	case ".m4a":
		return "audio/mp4"
	default:
		return ""
	}
}
