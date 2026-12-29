package tool

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/magicwubiao/go-magic/internal/voice"
	"github.com/magicwubiao/go-magic/pkg/config"
)

// ASRTool 语音转文字工具
type ASRTool struct {
	BaseTool
	manager *voice.Manager
}

// NewASRTool 创建 ASR 工具
func NewASRTool() *ASRTool {
	return &ASRTool{
		BaseTool: *NewBaseTool(
			"asr",
			"Convert speech/audio to text using various ASR providers (OpenAI Whisper, Azure Speech, Google Speech-to-Text, MiniMax ASR). Transcribe audio files or audio data to text with language support.",
			map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"audio_path": map[string]interface{}{
						"type":        "string",
						"description": "Path to audio file to transcribe (either audio_path or audio_data must be provided)",
					},
					"audio_data": map[string]interface{}{
						"type":        "string",
						"description": "Base64-encoded audio data (either audio_path or audio_data must be provided)",
					},
					"audio_url": map[string]interface{}{
						"type":        "string",
						"description": "URL to download audio file from",
					},
					"language": map[string]interface{}{
						"type":        "string",
						"description": "Language code (e.g., en, zh, ja, ko, de, fr, es). Auto-detected if not specified.",
						"default":     "",
					},
					"provider": map[string]interface{}{
						"type":        "string",
						"description": "ASR provider to use: openai, azure, google, minimax. Omit to use the configured default provider (Settings > Media).",
						"enum":        []string{"openai", "azure", "google", "minimax"},
					},
					"model": map[string]interface{}{
						"type":        "string",
						"description": "ASR model to use (provider-specific, e.g. 'whisper-1' for OpenAI, which also covers the hosted Whisper API)",
					},
					"format": map[string]interface{}{
						"type":        "string",
						"description": "Audio format hint: mp3, wav, ogg, m4a, flac (auto-detected if not specified)",
						"enum":        []string{"mp3", "wav", "ogg", "m4a", "flac", "webm", "auto"},
						"default":     "auto",
					},
				},
				"required": []string{},
			},
		),
	}
}

// SetManager sets the voice manager for the tool
func (t *ASRTool) SetManager(manager *voice.Manager) {
	t.manager = manager
}

// ValidateParams 验证参数
func (t *ASRTool) ValidateParams(params map[string]interface{}) error {
	// 检查是否提供了至少一个音频源
	hasSource := false
	if path, ok := params["audio_path"].(string); ok && path != "" {
		hasSource = true
	}
	if data, ok := params["audio_data"].(string); ok && data != "" {
		hasSource = true
	}
	if url, ok := params["audio_url"].(string); ok && url != "" {
		hasSource = true
	}

	if !hasSource {
		return fmt.Errorf("at least one audio source must be provided: audio_path, audio_data, or audio_url")
	}

	return ValidateParams(t.Schema(), params)
}

// Execute 执行 ASR
func (t *ASRTool) Execute(ctx context.Context, params map[string]interface{}) (interface{}, error) {
	// 获取参数
	// provider 缺省值取 config.json 的 voice.provider（与 TTS 同一套语义）。
	provider := voiceDefaultProvider()
	if p, ok := params["provider"].(string); ok && p != "" {
		provider = p
	}

	language := ""
	if l, ok := params["language"].(string); ok {
		language = l
	}

	model := ""
	if m, ok := params["model"].(string); ok {
		model = m
	}

	format := "auto"
	if f, ok := params["format"].(string); ok && f != "" {
		format = f
	}

	// 获取音频数据（manager 留到真正走内置路径时再建：注册表后端不需要它，
	// 而构造 manager 会额外读一次配置并建立 5 个 provider 实例）
	var audioData []byte
	var audioSource string
	var err error

	if audioPath, ok := params["audio_path"].(string); ok && audioPath != "" {
		// 从文件加载
		// 相对路径按会话工作目录解析（上传附件物化在 <workDir>/.magic-uploads/）；
		// 此前 filepath.Abs 只按进程 cwd 解析，上传音频的首调会直接找不到文件。
		absPath, err := resolveLocalMedia(ctx, audioPath)
		if err != nil {
			return nil, fmt.Errorf("invalid audio path: %w", err)
		}

		audioData, err = os.ReadFile(absPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read audio file: %w", err)
		}
		audioSource = absPath
	} else if audioBase64, ok := params["audio_data"].(string); ok && audioBase64 != "" {
		// 从 base64 解码
		audioData, err = base64.StdEncoding.DecodeString(audioBase64)
		if err != nil {
			return nil, fmt.Errorf("failed to decode audio data: %w", err)
		}
		audioSource = "base64 data"
	} else if audioURL, ok := params["audio_url"].(string); ok && audioURL != "" {
		// 从 URL 下载（包级函数，不依赖 manager）；先做 SSRF 校验，
		// 否则模型可以借此探测/抓取内网地址
		if verr := validateURL(audioURL); verr != nil {
			return nil, fmt.Errorf("invalid audio URL: %w", verr)
		}
		audioData, err = voice.DownloadAudio(ctx, audioURL)
		if err != nil {
			return nil, fmt.Errorf("failed to download audio: %w", err)
		}
		audioSource = audioURL
	} else {
		return nil, fmt.Errorf("no audio source provided")
	}

	// 验证音频数据
	if len(audioData) == 0 {
		return nil, fmt.Errorf("audio data is empty")
	}

	// 检测音频格式
	detectedFormat := voice.DetectAudioFormat(audioData)
	if detectedFormat == "unknown" && format != "auto" {
		detectedFormat = format
	}

	// 注册表里的后端（插件贡献的）优先，命中就不建 manager。
	if asr, ok := LookupASRBackend(provider); ok {
		return t.transcribeWithBackend(ctx, asr, TranscriptionRequest{
			Audio:    audioData,
			FileName: filepath.Base(audioSource),
			Language: language,
			Model:    model,
		}, provider, audioSource, detectedFormat, len(audioData))
	}

	// 回落到内置 voice.Manager
	manager := t.manager
	if manager == nil {
		cfg, cerr := config.Load()
		if cerr != nil {
			return nil, fmt.Errorf("failed to load config: %w", cerr)
		}

		voiceConfig := &voice.VoiceConfig{
			Provider: provider,
			Language: language,
			Model:    model,
		}
		if cfg.Voice != nil {
			voiceConfig.APIKey = cfg.Voice.APIKey
			voiceConfig.Region = cfg.Voice.Region
			voiceConfig.Providers = cfg.Voice.Providers
		}

		manager = voice.NewManager(voiceConfig)
	}

	// provider 可能是旧配置里残留的名字（内置的本地 whisper CLI 已移除）：manager
	// 构造时已把 config.Provider 归一到可用的一家，这里跟它对齐，否则会拿一个
	// 不存在的名字去 ASRWithProvider，报 "unknown provider: whisper"。
	if _, perr := manager.GetProvider(provider); perr != nil {
		provider = manager.GetConfig().Provider
	}

	// 执行 ASR
	var result *voice.VoiceResult
	if provider != "" && provider != manager.GetConfig().Provider {
		// 使用指定的 provider
		result, err = manager.ASRWithProvider(ctx, provider, audioData)
	} else {
		result, err = manager.ASR(ctx, audioData)
	}

	if err != nil {
		return nil, fmt.Errorf("ASR failed: %w", err)
	}

	// 返回结果
	return map[string]interface{}{
		"status":       "success",
		"text":         result.Text,
		"provider":     result.Provider,
		"language":     language,
		"audio_source": audioSource,
		"audio_format": detectedFormat,
		"duration_sec": result.Duration,
		"file_size":    len(audioData),
	}, nil
}

// ASRAvailableProvidersTool 获取可用的 ASR 提供商工具
type ASRAvailableProvidersTool struct {
	BaseTool
}

// NewASRAvailableProvidersTool 创建 ASR 可用提供商工具
func NewASRAvailableProvidersTool() *ASRAvailableProvidersTool {
	return &ASRAvailableProvidersTool{
		BaseTool: *NewBaseTool(
			"asr_available_providers",
			"Get list of available ASR providers and their configuration status.",
			map[string]interface{}{
				"type":       "object",
				"properties": map[string]interface{}{},
			},
		),
	}
}

// Execute 执行获取可用提供商
func (t *ASRAvailableProvidersTool) Execute(ctx context.Context, params map[string]interface{}) (interface{}, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}

	voiceConfig := &voice.VoiceConfig{}
	if cfg.Voice != nil {
		voiceConfig = cfg.Voice
	}

	manager := voice.NewManager(voiceConfig)

	allProviders := manager.GetProviders()
	availableProviders := manager.GetAvailableProviders()

	// 构建提供商信息
	providersInfo := make([]map[string]interface{}, 0)
	for _, name := range allProviders {
		provider, _ := manager.GetProvider(name)
		isAvailable := false
		for _, ap := range availableProviders {
			if ap == name {
				isAvailable = true
				break
			}
		}

		info := map[string]interface{}{
			"name":        name,
			"available":   isAvailable,
			"description": getProviderDescription(name),
		}

		if provider != nil {
			info["supports_tts"] = supportsTTS(name)
			info["supports_asr"] = supportsASR(name)
		}

		providersInfo = append(providersInfo, info)
	}

	// 追加注册表后端（插件贡献的）：它们不在 voice.Manager 里，但模型需要知道
	// 它们存在，否则只会看到 openai/azure 而永远选不到插件能力。
	regCfg := loadVoiceConfig()
	for _, name := range RegisteredSpeechProviders() {
		b, ok := LookupSpeechBackend(name)
		if !ok {
			continue
		}
		hasTTS, hasASR := SpeechCapability(name)
		providersInfo = append(providersInfo, map[string]interface{}{
			"name":         name,
			"available":    b.Available(regCfg),
			"description":  "Plugin-provided speech backend",
			"supports_tts": hasTTS,
			"supports_asr": hasASR,
		})
	}

	availableCount := 0
	for _, info := range providersInfo {
		if v, _ := info["available"].(bool); v {
			availableCount++
		}
	}

	supportedLanguages := voice.GetSupportedLanguages(voiceConfig.Provider)
	if info, ok := ProviderInfo(MediaKindSpeech, voiceConfig.Provider); ok &&
		len(info.Languages) > 0 && len(supportedLanguages) == 1 && supportedLanguages[0] == "en" {
		supportedLanguages = append([]string(nil), info.Languages...)
	}

	return map[string]interface{}{
		"providers":           providersInfo,
		"available_count":     availableCount,
		"total_count":         len(providersInfo),
		"active_provider":     voiceConfig.Provider,
		"supported_languages": supportedLanguages,
	}, nil
}

func getProviderDescription(name string) string {
	descriptions := map[string]string{
		"openai":     "OpenAI TTS/Whisper - High quality text-to-speech and speech recognition",
		"azure":      "Azure Speech Services - Microsoft's cloud-based speech services with extensive language support",
		"google":     "Google Cloud Text-to-Speech/Speech-to-Text - Google's neural speech services",
		"elevenlabs": "ElevenLabs - High-quality neural text-to-speech with voice cloning",
		"cosyvoice":  "Alibaba CosyVoice (DashScope) - Chinese/English neural TTS",
		"minimax":    "MiniMax Speech - TTS (speech-2.8) and ASR (asr-1.0)",
	}
	if desc, ok := descriptions[name]; ok {
		return desc
	}
	return "Unknown provider"
}

func supportsTTS(name string) bool {
	switch name {
	case "openai", "azure", "google", "elevenlabs":
		return true
	default:
		return false
	}
}

func supportsASR(name string) bool {
	switch name {
	case "openai", "azure", "google":
		return true
	case "elevenlabs":
		return false
	default:
		return false
	}
}

// TTSAvailableVoicesTool 获取可用的 TTS 声音工具
type TTSAvailableVoicesTool struct {
	BaseTool
}

// NewTTSAvailableVoicesTool 创建 TTS 可用声音工具
func NewTTSAvailableVoicesTool() *TTSAvailableVoicesTool {
	return &TTSAvailableVoicesTool{
		BaseTool: *NewBaseTool(
			"tts_available_voices",
			"Get list of available voices for a TTS provider and language.",
			map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"provider": map[string]interface{}{
						"type":        "string",
						"description": "TTS provider",
						"enum":        []string{"openai", "azure", "google", "elevenlabs", "cosyvoice", "minimax"},
						"default":     "openai",
					},
					"language": map[string]interface{}{
						"type":        "string",
						"description": "Language code",
						"default":     "en",
					},
				},
			},
		),
	}
}

// Execute 执行获取可用声音
func (t *TTSAvailableVoicesTool) Execute(ctx context.Context, params map[string]interface{}) (interface{}, error) {
	provider := "openai"
	if p, ok := params["provider"].(string); ok && p != "" {
		provider = p
	}

	language := "en"
	if l, ok := params["language"].(string); ok && l != "" {
		language = l
	}

	voices := voice.GetAvailableVoices(provider, language)
	supportedLanguages := voice.GetSupportedLanguages(provider)
	// voice 包只覆盖 openai/elevenlabs/azure/google；cosyvoice / minimax 是注册表里
	// 的内置语音后端，voice.GetAvailableVoices 会回落成 ["default"]、语言回落成
	// ["en"]——对模型毫无信息量。用 catalog 的默认音色 / 语言兜底。
	if info, ok := ProviderInfo(MediaKindSpeech, provider); ok {
		if len(voices) == 1 && voices[0] == "default" && info.DefaultVoice != "" {
			voices = []string{info.DefaultVoice}
		}
		if len(info.Languages) > 0 && len(supportedLanguages) == 1 && supportedLanguages[0] == "en" {
			supportedLanguages = append([]string(nil), info.Languages...)
		}
	}

	result := map[string]interface{}{
		"provider":            provider,
		"language":            language,
		"voices":              voices,
		"supported_languages": supportedLanguages,
		"voice_count":         len(voices),
	}
	// 注册表后端（插件）自报声音列表：内核不知道它有哪些声音，但必须说明
	// "空列表 != 没有这个 provider"，否则模型会以为参数写错了。
	if _, hasTTS := LookupTTSBackend(provider); hasTTS {
		result["plugin_backend"] = true
		result["note"] = "This provider is contributed by a plugin; use the voice IDs documented by that plugin. " +
			"An empty voice list here does not mean the provider is unavailable."
	}
	return result, nil
}

// AudioPlayTool 播放音频工具
type AudioPlayTool struct {
	BaseTool
}

// NewAudioPlayTool 创建音频播放工具
func NewAudioPlayTool() *AudioPlayTool {
	return &AudioPlayTool{
		BaseTool: *NewBaseTool(
			"audio_play",
			"Play audio file using system audio player.",
			map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"audio_path": map[string]interface{}{
						"type":        "string",
						"description": "Path to audio file to play",
					},
					"audio_data": map[string]interface{}{
						"type":        "string",
						"description": "Base64-encoded audio data to play",
					},
					"audio_url": map[string]interface{}{
						"type":        "string",
						"description": "URL to download and play audio from",
					},
				},
				"required": []string{},
			},
		),
	}
}

// Execute 执行播放音频
func (t *AudioPlayTool) Execute(ctx context.Context, params map[string]interface{}) (interface{}, error) {
	var audioData []byte
	var audioSource string
	var err error

	manager := voice.NewManager(nil)

	if audioPath, ok := params["audio_path"].(string); ok && audioPath != "" {
		// 相对路径按会话工作目录解析（上传附件物化在 <workDir>/.magic-uploads/）；
		// 此前 filepath.Abs 只按进程 cwd 解析，上传音频的首调会直接找不到文件。
		absPath, err := resolveLocalMedia(ctx, audioPath)
		if err != nil {
			return nil, fmt.Errorf("invalid audio path: %w", err)
		}

		audioData, err = os.ReadFile(absPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read audio file: %w", err)
		}
		audioSource = absPath
	} else if audioBase64, ok := params["audio_data"].(string); ok && audioBase64 != "" {
		audioData, err = base64.StdEncoding.DecodeString(audioBase64)
		if err != nil {
			return nil, fmt.Errorf("failed to decode audio data: %w", err)
		}
		audioSource = "base64 data"
	} else if audioURL, ok := params["audio_url"].(string); ok && audioURL != "" {
		if verr := validateURL(audioURL); verr != nil {
			return nil, fmt.Errorf("invalid audio URL: %w", verr)
		}
		audioData, err = manager.DownloadAudio(ctx, audioURL)
		if err != nil {
			return nil, fmt.Errorf("failed to download audio: %w", err)
		}
		audioSource = audioURL
	} else {
		return nil, fmt.Errorf("no audio source provided (audio_path, audio_data, or audio_url)")
	}

	// 播放音频
	if err := voice.PlayAudio(audioData); err != nil {
		// 提供更详细的错误信息
		errMsg := err.Error()
		if strings.Contains(errMsg, "no audio player found") {
			return nil, fmt.Errorf("no audio player found. Please install one of: mpg123, mpg321, ffplay, or paplay (Linux); afplay (macOS)")
		}
		return nil, fmt.Errorf("failed to play audio: %w", err)
	}

	format := voice.DetectAudioFormat(audioData)
	duration := voice.GetAudioDuration(audioData, format)

	return map[string]interface{}{
		"status":       "success",
		"audio_source": audioSource,
		"format":       format,
		"duration_sec": duration,
		"file_size":    len(audioData),
	}, nil
}

// AudioDownloadTool 下载音频工具
type AudioDownloadTool struct {
	BaseTool
}

// NewAudioDownloadTool 创建音频下载工具
func NewAudioDownloadTool() *AudioDownloadTool {
	return &AudioDownloadTool{
		BaseTool: *NewBaseTool(
			"audio_download",
			"Download audio from URL and save to file.",
			map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"url": map[string]interface{}{
						"type":        "string",
						"description": "URL to download audio from (required)",
					},
					"output_path": map[string]interface{}{
						"type":        "string",
						"description": "Output file path (default: auto-detected from URL or ~/download_audio.<ext>)",
					},
					"play": map[string]interface{}{
						"type":        "boolean",
						"description": "Play the audio after download",
						"default":     false,
					},
				},
				"required": []string{"url"},
			},
		),
	}
}

// Execute 执行下载音频
func (t *AudioDownloadTool) Execute(ctx context.Context, params map[string]interface{}) (interface{}, error) {
	url, ok := params["url"].(string)
	if !ok || url == "" {
		return nil, fmt.Errorf("url is required")
	}

	manager := voice.NewManager(nil)

	// 先做 SSRF 校验：url 来自模型参数，不能直接抓内网地址
	if verr := validateURL(url); verr != nil {
		return nil, fmt.Errorf("invalid audio URL: %w", verr)
	}

	// 下载音频
	audioData, err := manager.DownloadAudio(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("failed to download audio: %w", err)
	}

	// 检测格式
	format := voice.DetectAudioFormat(audioData)
	if format == "unknown" {
		format = "mp3" // 默认使用 mp3
	}

	// 确定输出路径：默认落到会话工作目录。此前默认写 $HOME，
	// 等于给模型开了一条绕过 write_file 沙箱的任意路径写入通道。
	outputPath, _ := params["output_path"].(string)
	if outputPath == "" {
		filename := "download_audio." + format
		// 去掉 query 再取末段，避免 "a.mp3?token=xxx" 变成带参数的非法文件名。
		parts := strings.Split(strings.Split(url, "?")[0], "/")
		if last := parts[len(parts)-1]; last != "" && strings.Contains(last, ".") {
			filename = last
		}
		outputPath = filename
	}

	absPath, err := resolvePath(ctx, outputPath)
	if err != nil {
		return nil, fmt.Errorf("invalid output path: %w", err)
	}

	// 确保目录存在
	dir := filepath.Dir(absPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create output directory: %w", err)
	}

	// 原子写：避免进程中断留下半截音频
	if err := writeMediaFileAtomic(absPath, audioData, 0644); err != nil {
		return nil, fmt.Errorf("failed to save audio: %w", err)
	}

	// 如果需要播放
	play := false
	if p, ok := params["play"].(bool); ok {
		play = p
	}

	played := false
	playError := ""
	if play {
		if perr := voice.PlayAudio(audioData); perr != nil {
			// 播放失败不影响已落盘的产物，但要如实回显而不是吞掉
			playError = perr.Error()
		} else {
			played = true
		}
	}

	duration := voice.GetAudioDuration(audioData, format)

	result := map[string]interface{}{
		"status":       "success",
		"url":          url,
		"output_path":  absPath,
		"format":       format,
		"duration_sec": duration,
		"file_size":    len(audioData),
		"played":       played,
	}
	if playError != "" {
		result["play_error"] = playError
	}
	return result, nil
}
