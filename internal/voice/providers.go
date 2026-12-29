package voice

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// HTTPClient is the HTTP client used for API requests
var HTTPClient = &http.Client{
	Timeout: 60 * time.Second,
}

// ProviderConfig holds configuration for voice providers
type ProviderConfig struct {
	APIKey   string
	APIURL   string
	Region   string
	Model    string
	Voice    string
	Language string
	Speed    float64
	Pitch    float64
}

// OpenAIProvider implements OpenAI TTS
// Docs: https://platform.openai.com/docs/guides/text-to-speech
type OpenAIProvider struct {
	config *ProviderConfig
}

// NewOpenAIProvider creates a new OpenAI TTS provider
func NewOpenAIProvider(config *ProviderConfig) *OpenAIProvider {
	if config == nil {
		config = &ProviderConfig{}
	}
	return &OpenAIProvider{config: config}
}

func (p *OpenAIProvider) Name() string { return "openai" }

func (p *OpenAIProvider) IsAvailable() bool {
	return p.config.APIKey != ""
}

func (p *OpenAIProvider) TTS(ctx context.Context, text string) ([]byte, error) {
	if p.config.APIKey == "" {
		return nil, fmt.Errorf("OpenAI API key not configured")
	}

	model := p.config.Model
	if model == "" {
		model = DefaultModelFor("openai")
	}

	voice := p.config.Voice
	if voice == "" {
		voice = DefaultVoiceFor("openai")
	}

	speed := p.config.Speed
	if speed == 0 {
		speed = 1.0
	}

	reqBody := map[string]interface{}{
		"model": model,
		"input": text,
		"voice": voice,
		"speed": speed,
	}

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", "https://api.openai.com/v1/audio/speech", bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+p.config.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("OpenAI API error: %s - %s", resp.Status, string(body))
	}

	return io.ReadAll(resp.Body)
}

func (p *OpenAIProvider) ASR(ctx context.Context, audio []byte) (string, error) {
	if p.config.APIKey == "" {
		return "", fmt.Errorf("OpenAI API key not configured")
	}

	// 托管版 Whisper 的模型名固定是 whisper-1，与本地 whisper 的尺寸档
	// （base/small/...，见 defaults.go）不是一回事，不要合并成同一个常量。
	model := p.config.Model
	if model == "" {
		model = "whisper-1"
	}

	// Create multipart form data
	var body bytes.Buffer

	// Write audio file
	fmt.Fprintf(&body, "--boundary\r\n")
	fmt.Fprintf(&body, "Content-Disposition: form-data; name=\"file\"; filename=\"audio.mp3\"\r\n")
	fmt.Fprintf(&body, "Content-Type: audio/mpeg\r\n\r\n")
	body.Write(audio)
	fmt.Fprintf(&body, "\r\n")

	// Write model
	fmt.Fprintf(&body, "--boundary\r\n")
	fmt.Fprintf(&body, "Content-Disposition: form-data; name=\"model\"\r\n\r\n")
	fmt.Fprintf(&body, "%s\r\n", model)
	fmt.Fprintf(&body, "--boundary--\r\n")

	req, err := http.NewRequestWithContext(ctx, "POST", "https://api.openai.com/v1/audio/transcriptions", &body)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+p.config.APIKey)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=boundary")

	resp, err := HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("OpenAI API error: %s - %s", resp.Status, string(respBody))
	}

	var result struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("failed to decode response: %w", err)
	}

	return result.Text, nil
}

func (p *OpenAIProvider) StreamTTS(ctx context.Context, text string) (<-chan []byte, error) {
	ch := make(chan []byte, 10)

	go func() {
		defer close(ch)

		audio, err := p.TTS(ctx, text)
		if err != nil {
			return
		}

		// Send in chunks
		chunkSize := 4096
		for i := 0; i < len(audio); i += chunkSize {
			end := i + chunkSize
			if end > len(audio) {
				end = len(audio)
			}
			select {
			case ch <- audio[i:end]:
			case <-ctx.Done():
				return
			}
		}
	}()

	return ch, nil
}

func (p *OpenAIProvider) StreamASR(ctx context.Context, audio <-chan []byte) (<-chan string, error) {
	ch := make(chan string, 10)

	go func() {
		defer close(ch)

		// Collect audio chunks
		var fullAudio []byte
		for chunk := range audio {
			fullAudio = append(fullAudio, chunk...)
		}

		if len(fullAudio) == 0 {
			return
		}

		text, err := p.ASR(ctx, fullAudio)
		if err != nil {
			return
		}

		select {
		case ch <- text:
		case <-ctx.Done():
		}
	}()

	return ch, nil
}

// ElevenLabsProvider implements ElevenLabs TTS
// Docs: https://elevenlabs.io/docs/api-reference/text-to-speech
type ElevenLabsProvider struct {
	config *ProviderConfig
}

// NewElevenLabsProvider creates a new ElevenLabs TTS provider
func NewElevenLabsProvider(config *ProviderConfig) *ElevenLabsProvider {
	if config == nil {
		config = &ProviderConfig{}
	}
	return &ElevenLabsProvider{config: config}
}

func (p *ElevenLabsProvider) Name() string { return "elevenlabs" }

func (p *ElevenLabsProvider) IsAvailable() bool {
	return p.config.APIKey != ""
}

func (p *ElevenLabsProvider) TTS(ctx context.Context, text string) ([]byte, error) {
	if p.config.APIKey == "" {
		return nil, fmt.Errorf("ElevenLabs API key not configured")
	}

	voiceID := p.config.Voice
	if voiceID == "" {
		voiceID = DefaultVoiceFor("elevenlabs")
	}

	model := p.config.Model
	if model == "" {
		model = DefaultModelFor("elevenlabs")
	}

	speed := p.config.Speed
	if speed == 0 {
		speed = 1.0
	}

	reqBody := map[string]interface{}{
		"text":     text,
		"model_id": model,
		"voice_settings": map[string]interface{}{
			"stability":         0.5,
			"similarity_boost":  0.75,
			"style":             0.0,
			"use_speaker_boost": true,
			"speed":             speed,
		},
	}

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	url := fmt.Sprintf("https://api.elevenlabs.io/v1/text-to-speech/%s", voiceID)
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("xi-api-key", p.config.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "audio/mpeg")

	resp, err := HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("ElevenLabs API error: %s - %s", resp.Status, string(body))
	}

	return io.ReadAll(resp.Body)
}

func (p *ElevenLabsProvider) ASR(ctx context.Context, audio []byte) (string, error) {
	return "", fmt.Errorf("ElevenLabs does not support ASR")
}

func (p *ElevenLabsProvider) StreamTTS(ctx context.Context, text string) (<-chan []byte, error) {
	ch := make(chan []byte, 10)

	go func() {
		defer close(ch)

		audio, err := p.TTS(ctx, text)
		if err != nil {
			return
		}

		chunkSize := 4096
		for i := 0; i < len(audio); i += chunkSize {
			end := i + chunkSize
			if end > len(audio) {
				end = len(audio)
			}
			select {
			case ch <- audio[i:end]:
			case <-ctx.Done():
				return
			}
		}
	}()

	return ch, nil
}

func (p *ElevenLabsProvider) StreamASR(ctx context.Context, audio <-chan []byte) (<-chan string, error) {
	return nil, fmt.Errorf("ElevenLabs does not support ASR")
}

// AzureProvider implements Azure Speech Services
// Docs: https://docs.microsoft.com/en-us/azure/cognitive-services/speech-service/
type AzureProvider struct {
	config *ProviderConfig
}

// NewAzureProvider creates a new Azure Speech provider
func NewAzureProvider(config *ProviderConfig) *AzureProvider {
	if config == nil {
		config = &ProviderConfig{}
	}
	return &AzureProvider{config: config}
}

func (p *AzureProvider) Name() string { return "azure" }

func (p *AzureProvider) IsAvailable() bool {
	return p.config.APIKey != "" && p.config.Region != ""
}

func (p *AzureProvider) TTS(ctx context.Context, text string) ([]byte, error) {
	if p.config.APIKey == "" || p.config.Region == "" {
		return nil, fmt.Errorf("Azure Speech API key and region not configured")
	}

	language := p.config.Language
	if language == "" {
		language = "en-US"
	}

	voiceName := p.config.Voice
	if voiceName == "" {
		// 按语言取默认音色（表在 defaults.go，设置页占位用的是同一张）。
		voiceName = DefaultVoiceForLanguage("azure", language)
	}

	speed := p.config.Speed
	if speed == 0 {
		speed = 1.0
	}

	pitch := p.config.Pitch

	// SSML for more control
	ssml := fmt.Sprintf(`<speak version="1.0" xmlns="http://www.w3.org/2001/10/synthesis" xml:lang="%s">
		<voice name="%s">
			<prosody rate="%.1f" pitch="%+.1f%%">%s</prosody>
		</voice>
	</speak>`, language, voiceName, (speed-1)*100, pitch*10, escapeXML(text))

	url := fmt.Sprintf("https://%s.tts.speech.microsoft.com/cognitiveservices/v1", p.config.Region)
	req, err := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader(ssml))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Ocp-Apim-Subscription-Key", p.config.APIKey)
	req.Header.Set("Content-Type", "application/ssml+xml")
	req.Header.Set("X-Microsoft-OutputFormat", "audio-16khz-128kbitrate-mono-mp3")

	resp, err := HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("Azure API error: %s - %s", resp.Status, string(body))
	}

	return io.ReadAll(resp.Body)
}

func (p *AzureProvider) ASR(ctx context.Context, audio []byte) (string, error) {
	if p.config.APIKey == "" || p.config.Region == "" {
		return "", fmt.Errorf("Azure Speech API key and region not configured")
	}

	language := p.config.Language
	if language == "" {
		language = "en-US"
	}

	url := fmt.Sprintf("https://%s.stt.speech.microsoft.com/speech/recognition/conversation/cognitiveservices/v1?language=%s", p.config.Region, language)
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(audio))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Ocp-Apim-Subscription-Key", p.config.APIKey)
	req.Header.Set("Content-Type", "audio/wav")

	resp, err := HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("Azure API error: %s - %s", resp.Status, string(body))
	}

	var result struct {
		RecognitionStatus string `json:"RecognitionStatus"`
		DisplayText       string `json:"DisplayText"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("failed to decode response: %w", err)
	}

	if result.RecognitionStatus != "Success" {
		return "", fmt.Errorf("recognition failed: %s", result.RecognitionStatus)
	}

	return result.DisplayText, nil
}

func (p *AzureProvider) StreamTTS(ctx context.Context, text string) (<-chan []byte, error) {
	ch := make(chan []byte, 10)

	go func() {
		defer close(ch)

		audio, err := p.TTS(ctx, text)
		if err != nil {
			return
		}

		chunkSize := 4096
		for i := 0; i < len(audio); i += chunkSize {
			end := i + chunkSize
			if end > len(audio) {
				end = len(audio)
			}
			select {
			case ch <- audio[i:end]:
			case <-ctx.Done():
				return
			}
		}
	}()

	return ch, nil
}

func (p *AzureProvider) StreamASR(ctx context.Context, audio <-chan []byte) (<-chan string, error) {
	ch := make(chan string, 10)

	go func() {
		defer close(ch)

		var fullAudio []byte
		for chunk := range audio {
			fullAudio = append(fullAudio, chunk...)
		}

		if len(fullAudio) == 0 {
			return
		}

		text, err := p.ASR(ctx, fullAudio)
		if err != nil {
			return
		}

		select {
		case ch <- text:
		case <-ctx.Done():
		}
	}()

	return ch, nil
}

// GoogleTTSProvider implements Google Cloud Text-to-Speech
// Docs: https://cloud.google.com/text-to-speech/docs
type GoogleTTSProvider struct {
	config *ProviderConfig
}

// NewGoogleTTSProvider creates a new Google TTS provider
func NewGoogleTTSProvider(config *ProviderConfig) *GoogleTTSProvider {
	if config == nil {
		config = &ProviderConfig{}
	}
	return &GoogleTTSProvider{config: config}
}

func (p *GoogleTTSProvider) Name() string { return "google" }

func (p *GoogleTTSProvider) IsAvailable() bool {
	return p.config.APIKey != ""
}

func (p *GoogleTTSProvider) TTS(ctx context.Context, text string) ([]byte, error) {
	if p.config.APIKey == "" {
		return nil, fmt.Errorf("Google API key not configured")
	}

	language := p.config.Language
	if language == "" {
		language = "en-US"
	}

	voiceName := p.config.Voice
	if voiceName == "" {
		voiceName = DefaultVoiceForLanguage("google", language)
	}

	speed := p.config.Speed
	if speed == 0 {
		speed = 1.0
	}

	pitch := p.config.Pitch

	reqBody := map[string]interface{}{
		"input": map[string]interface{}{
			"text": text,
		},
		"voice": map[string]interface{}{
			"languageCode": language,
			"name":         voiceName,
		},
		"audioConfig": map[string]interface{}{
			"audioEncoding": "MP3",
			"speakingRate":  speed,
			"pitch":         pitch,
		},
	}

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	url := "https://texttospeech.googleapis.com/v1/text:synthesize"
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", p.config.APIKey)

	resp, err := HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("Google API error: %s - %s", resp.Status, string(body))
	}

	var result struct {
		AudioContent string `json:"audioContent"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	// Decode base64 audio
	return base64DecodeString(result.AudioContent)
}

func (p *GoogleTTSProvider) ASR(ctx context.Context, audio []byte) (string, error) {
	if p.config.APIKey == "" {
		return "", fmt.Errorf("Google API key not configured")
	}

	language := p.config.Language
	if language == "" {
		language = "en-US"
	}

	// Encode audio to base64
	audioB64 := base64EncodeData(audio)

	reqBody := map[string]interface{}{
		"config": map[string]interface{}{
			"encoding":        "MP3",
			"sampleRateHertz": 16000,
			"languageCode":    language,
		},
		"audio": map[string]interface{}{
			"content": audioB64,
		},
	}

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("failed to marshal request: %w", err)
	}

	url := "https://speech.googleapis.com/v1/speech:recognize"
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", p.config.APIKey)

	resp, err := HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("Google API error: %s - %s", resp.Status, string(body))
	}

	var result struct {
		Results []struct {
			Alternatives []struct {
				Transcript string  `json:"transcript"`
				Confidence float64 `json:"confidence"`
			} `json:"alternatives"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("failed to decode response: %w", err)
	}

	if len(result.Results) == 0 || len(result.Results[0].Alternatives) == 0 {
		return "", fmt.Errorf("no speech recognized")
	}

	return result.Results[0].Alternatives[0].Transcript, nil
}

func (p *GoogleTTSProvider) StreamTTS(ctx context.Context, text string) (<-chan []byte, error) {
	ch := make(chan []byte, 10)

	go func() {
		defer close(ch)

		audio, err := p.TTS(ctx, text)
		if err != nil {
			return
		}

		chunkSize := 4096
		for i := 0; i < len(audio); i += chunkSize {
			end := i + chunkSize
			if end > len(audio) {
				end = len(audio)
			}
			select {
			case ch <- audio[i:end]:
			case <-ctx.Done():
				return
			}
		}
	}()

	return ch, nil
}

func (p *GoogleTTSProvider) StreamASR(ctx context.Context, audio <-chan []byte) (<-chan string, error) {
	ch := make(chan string, 10)

	go func() {
		defer close(ch)

		var fullAudio []byte
		for chunk := range audio {
			fullAudio = append(fullAudio, chunk...)
		}

		if len(fullAudio) == 0 {
			return
		}

		text, err := p.ASR(ctx, fullAudio)
		if err != nil {
			return
		}

		select {
		case ch <- text:
		case <-ctx.Done():
		}
	}()

	return ch, nil
}

// Helper functions

func escapeXML(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, `"`, "&quot;")
	s = strings.ReplaceAll(s, "'", "&apos;")
	return s
}

// base64EncodeData encodes bytes to base64 string
func base64EncodeData(data []byte) string {
	const base64Chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	if len(data) == 0 {
		return ""
	}

	var result strings.Builder
	result.Grow((len(data) + 2) / 3 * 4)

	for i := 0; i < len(data); i += 3 {
		b1 := data[i]
		b2 := byte(0)
		b3 := byte(0)

		if i+1 < len(data) {
			b2 = data[i+1]
		}
		if i+2 < len(data) {
			b3 = data[i+2]
		}

		idx1 := b1 >> 2
		idx2 := ((b1 & 0x03) << 4) | (b2 >> 4)
		idx3 := ((b2 & 0x0F) << 2) | (b3 >> 6)
		idx4 := b3 & 0x3F

		result.WriteByte(base64Chars[idx1])
		result.WriteByte(base64Chars[idx2])

		if i+1 < len(data) {
			result.WriteByte(base64Chars[idx3])
		} else {
			result.WriteByte('=')
		}

		if i+2 < len(data) {
			result.WriteByte(base64Chars[idx4])
		} else {
			result.WriteByte('=')
		}
	}

	return result.String()
}

// base64DecodeString decodes base64 string to bytes
func base64DecodeString(s string) ([]byte, error) {
	if len(s) == 0 {
		return nil, nil
	}

	// Remove padding
	s = strings.TrimRight(s, "=")

	var result strings.Builder
	result.Grow(len(s) * 3 / 4)

	decodeChar := func(c byte) byte {
		if c >= 'A' && c <= 'Z' {
			return c - 'A'
		}
		if c >= 'a' && c <= 'z' {
			return c - 'a' + 26
		}
		if c >= '0' && c <= '9' {
			return c - '0' + 52
		}
		if c == '+' {
			return 62
		}
		if c == '/' {
			return 63
		}
		return 0
	}

	for i := 0; i < len(s); i += 4 {
		var buf [3]byte
		n := 0

		c1 := decodeChar(s[i])
		c2 := decodeChar(s[i+1])
		buf[0] = (c1 << 2) | (c2 >> 4)
		n = 1

		var c3 byte
		if i+2 < len(s) {
			c3 = decodeChar(s[i+2])
			buf[1] = ((c2 & 0x0F) << 4) | (c3 >> 2)
			n = 2
		}

		if i+3 < len(s) {
			c4 := decodeChar(s[i+3])
			buf[2] = ((c3 & 0x03) << 6) | c4
			n = 3
		}

		result.Write(buf[:n])
	}

	return []byte(result.String()), nil
}

// GetAvailableVoices returns available voices for a provider and language
func GetAvailableVoices(provider, language string) []string {
	switch provider {
	case "openai":
		return []string{"alloy", "echo", "fable", "onyx", "nova", "shimmer"}
	case "elevenlabs":
		return []string{
			"21m00Tcm4TlvDq8ikWAM", // Rachel
			"AZnzlk1XvdvUeBnXmlld", // Domi
			"EXAVITQu4vr4xnSDxMaL", // Bella
			"ErXwobaYiN019PkySvjV", // Antoni
			"MF3mGyEYCl7XYWbV9V6O", // Elli
			"TxGEqnHWrfWFTfGW9XjX", // Josh
			"VR6AewLTigWG4xSOukaG", // Arnold
			"pNInz6obpgDQGcFmaJgB", // Adam
			"yoZ06aMxZJJ28mfd3POQ", // Sam
		}
	case "azure":
		voices := map[string][]string{
			"en": {"en-US-JennyNeural", "en-US-GuyNeural", "en-GB-SoniaNeural", "en-AU-NatashaNeural"},
			"zh": {"zh-CN-XiaoxiaoNeural", "zh-CN-YunxiNeural", "zh-CN-YunjianNeural", "zh-HK-HiuMaanNeural"},
			"ja": {"ja-JP-NanamiNeural", "ja-JP-KeitaNeural"},
			"ko": {"ko-KR-SunHiNeural", "ko-KR-InJoonNeural"},
			"de": {"de-DE-KatjaNeural", "de-DE-ConradNeural"},
			"fr": {"fr-FR-DeniseNeural", "fr-FR-HenriNeural"},
			"es": {"es-ES-ElviraNeural", "es-ES-AlvaroNeural"},
		}
		if v, ok := voices[language]; ok {
			return v
		}
		return voices["en"]
	case "google":
		return []string{
			"Standard-A", "Standard-B", "Standard-C", "Standard-D",
			"Wavenet-A", "Wavenet-B", "Wavenet-C", "Wavenet-D",
		}
	default:
		return []string{"default"}
	}
}

// GetSupportedLanguages returns supported languages for a provider
func GetSupportedLanguages(provider string) []string {
	switch provider {
	case "openai":
		return []string{"en", "zh", "ja", "ko", "de", "fr", "es", "it", "pt", "ru", "ar", "hi"}
	case "elevenlabs":
		return []string{"en", "zh", "ja", "ko", "de", "fr", "es", "it", "pt", "pl", "hi", "ar"}
	case "azure":
		return []string{"en-US", "en-GB", "zh-CN", "zh-HK", "ja-JP", "ko-KR", "de-DE", "fr-FR", "es-ES", "it-IT", "pt-BR", "ru-RU", "ar-SA", "hi-IN"}
	case "google":
		return []string{"en-US", "en-GB", "zh-CN", "ja-JP", "ko-KR", "de-DE", "fr-FR", "es-ES", "it-IT", "pt-BR", "ru-RU", "ar-XA", "hi-IN"}
	default:
		return []string{"en"}
	}
}

// PlayAudio plays audio using system audio player.
//
// 临时文件按真实格式带扩展名（此前一律 .mp3，WAV/OGG 在部分播放器上会被
// 当成损坏文件）；Windows 下的等待时长改为按音频实际时长计算，不再固定
// Start-Sleep -Seconds 10 —— 一句 2 秒的播报以前也要阻塞 10 秒。
func PlayAudio(audio []byte) error {
	if len(audio) == 0 {
		return fmt.Errorf("audio data is empty")
	}
	format := DetectAudioFormat(audio)
	ext := ".mp3"
	switch format {
	case "wav", "ogg", "flac", "m4a":
		ext = "." + format
	}
	// Save to temp file
	tmpFile, err := os.CreateTemp("", "magic-audio-*"+ext)
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if _, err := tmpFile.Write(audio); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to write audio: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close temp audio: %w", err)
	}

	// Play based on OS
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("afplay", tmpPath)
	case "linux":
		// Try different players
		if _, err := exec.LookPath("mpg123"); err == nil {
			cmd = exec.Command("mpg123", "-q", tmpPath)
		} else if _, err := exec.LookPath("mpg321"); err == nil {
			cmd = exec.Command("mpg321", "-q", tmpPath)
		} else if _, err := exec.LookPath("ffplay"); err == nil {
			cmd = exec.Command("ffplay", "-nodisp", "-autoexit", "-loglevel", "quiet", tmpPath)
		} else if _, err := exec.LookPath("paplay"); err == nil {
			cmd = exec.Command("paplay", tmpPath)
		} else {
			return fmt.Errorf("no audio player found (tried mpg123, mpg321, ffplay, paplay)")
		}
	case "windows":
		// 用 PowerShell 调 MediaPlayer 播放，按估算时长等待（下限 1.5s、上限 300s），
		// 路径用单引号字面量并转义单引号，避免路径里的 ' 截断脚本。
		waitMs := int(GetAudioDuration(audio, format)*1000) + 800
		if waitMs < 1500 {
			waitMs = 1500
		}
		if waitMs > 300000 {
			waitMs = 300000
		}
		psPath := strings.ReplaceAll(tmpPath, "'", "''")
		psCmd := fmt.Sprintf(`Add-Type -AssemblyName presentationCore; $p = New-Object System.Windows.Media.MediaPlayer; $p.Open('%s'); $p.Play(); Start-Sleep -Milliseconds %d; $p.Close()`, psPath, waitMs)
		cmd = exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", psCmd)
	default:
		return fmt.Errorf("unsupported operating system: %s", runtime.GOOS)
	}

	return cmd.Run()
}

// MaxAudioDownloadBytes 是音频下载的体积上限：64MB 约等于 1 小时 128kbps mp3，
// 既覆盖正常音频场景，也挡住指向大文件的 URL 把内存打满。
const MaxAudioDownloadBytes = 64 << 20

// DownloadAudio downloads audio from URL
func DownloadAudio(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := HTTPClient.Do(req)
	if err != nil {
		// 这里不加 "failed to download audio" 前缀：所有调用方（asr_tool、
		// agentplugin、语音合成）都会自己包一层，重复前缀会变成
		// "failed to download audio: failed to download audio: ..."。
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %s", resp.Status)
	}
	if resp.ContentLength > MaxAudioDownloadBytes {
		return nil, fmt.Errorf("audio too large: %d bytes (limit %d)", resp.ContentLength, MaxAudioDownloadBytes)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxAudioDownloadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read audio data: %w", err)
	}
	if int64(len(data)) > MaxAudioDownloadBytes {
		return nil, fmt.Errorf("audio exceeds %d bytes", MaxAudioDownloadBytes)
	}
	return data, nil
}

// DetectAudioFormat detects audio format from data
func DetectAudioFormat(data []byte) string {
	if len(data) < 4 {
		return "unknown"
	}

	// MP3: ID3 or MPEG sync word
	if string(data[:3]) == "ID3" || (data[0] == 0xFF && (data[1]&0xE0) == 0xE0) {
		return "mp3"
	}

	// WAV: RIFF header
	if string(data[:4]) == "RIFF" {
		return "wav"
	}

	// OGG
	if string(data[:4]) == "OggS" {
		return "ogg"
	}

	// FLAC
	if string(data[:4]) == "fLaC" {
		return "flac"
	}

	// M4A/AAC
	if string(data[:4]) == "ftyp" || string(data[4:8]) == "ftyp" {
		return "m4a"
	}

	return "unknown"
}

// ConvertAudioFormat converts audio to different format using ffmpeg
func ConvertAudioFormat(input []byte, outputFormat string) ([]byte, error) {
	// Check if ffmpeg is available
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, fmt.Errorf("ffmpeg not found, please install ffmpeg")
	}

	// Create temp files
	tmpDir, err := os.MkdirTemp("", "audio-convert-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	inputPath := filepath.Join(tmpDir, "input.audio")
	outputPath := filepath.Join(tmpDir, "output."+outputFormat)

	if err := os.WriteFile(inputPath, input, 0644); err != nil {
		return nil, fmt.Errorf("failed to write input file: %w", err)
	}

	// Run ffmpeg
	cmd := exec.Command("ffmpeg",
		"-i", inputPath,
		"-y",
		"-loglevel", "error",
		outputPath,
	)

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg conversion failed: %w", err)
	}

	return os.ReadFile(outputPath)
}

// GetAudioDuration estimates audio duration in seconds.
//
// WAV 解析 RIFF/fmt/data 头拿到精确字节率；MP3 解析首个 MPEG Layer III 帧头
// 的码率按 CBR 计算（跳过 ID3v2 标签）。解析不出来时才回落到旧的字节率估算，
// 不再把 24kHz 单声道 WAV 按 44.1kHz 立体声算成一半时长。
func GetAudioDuration(audio []byte, format string) float64 {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "wav":
		if d, ok := wavDuration(audio); ok {
			return d
		}
		return float64(len(audio)) / 176400.0
	case "mp3":
		if d, ok := mp3Duration(audio); ok {
			return d
		}
		return float64(len(audio)) / 16000.0
	default:
		return float64(len(audio)) / 16000.0
	}
}

// wavDuration 解析 WAV 头：duration = data Chunk 字节数 / byteRate。
// 流式写入的 WAV 可能把 data size 写成 0 或 0xFFFFFFFF，此时按剩余字节算。
func wavDuration(data []byte) (float64, bool) {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return 0, false
	}
	var byteRate, dataSize uint32
	off := 12
	for off+8 <= len(data) {
		id := string(data[off : off+4])
		size := binary.LittleEndian.Uint32(data[off+4 : off+8])
		body := off + 8
		switch id {
		case "fmt ":
			// fmt chunk: audioFormat(2) channels(2) sampleRate(4) byteRate(4) ...
			if body+16 <= len(data) {
				byteRate = binary.LittleEndian.Uint32(data[body+8 : body+12])
			}
		case "data":
			remaining := len(data) - body
			if remaining < 0 {
				remaining = 0
			}
			if size == 0 || size == 0xFFFFFFFF || int(size) > remaining {
				size = uint32(remaining)
			}
			dataSize = size
			off = len(data) // 拿到 data 即可停止
			continue
		}
		step := int64(8) + int64(size)
		if size%2 == 1 {
			step++ // RIFF chunk 按偶数字节对齐
		}
		if step <= 0 || int64(off)+step > int64(len(data)) {
			break
		}
		off += int(step)
	}
	if byteRate == 0 || dataSize == 0 {
		return 0, false
	}
	return float64(dataSize) / float64(byteRate), true
}

// mp3BitrateV1L3 / mp3BitrateV2L3 是 MPEG Layer III 的码率表（kbps），
// 下标是帧头里的 bitrate index（0 表示 free、15 表示非法）。
var (
	mp3BitrateV1L3 = [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	mp3BitrateV2L3 = [16]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
)

// mp3Duration 解析首个 MPEG Layer III 帧头的码率，按 CBR 计算时长。
func mp3Duration(data []byte) (float64, bool) {
	off := 0
	// 跳过 ID3v2 标签（10 字节头 + syncsafe 长度）
	if len(data) > 10 && string(data[0:3]) == "ID3" {
		size := int(data[6]&0x7F)<<21 | int(data[7]&0x7F)<<14 | int(data[8]&0x7F)<<7 | int(data[9]&0x7F)
		off = 10 + size
	}
	for off+4 <= len(data) {
		if data[off] != 0xFF || data[off+1]&0xE0 != 0xE0 {
			off++
			continue
		}
		b1, b2 := data[off+1], data[off+2]
		version := (b1 >> 3) & 0x03 // 3 = MPEG1, 2 = MPEG2, 0 = MPEG2.5, 1 = 保留
		layer := (b1 >> 1) & 0x03   // 1 = Layer III
		bitrateIdx := int(b2 >> 4)
		if version == 1 || layer != 1 || bitrateIdx == 0 || bitrateIdx == 15 {
			off++
			continue
		}
		var bitrate int
		if version == 3 {
			bitrate = mp3BitrateV1L3[bitrateIdx]
		} else {
			bitrate = mp3BitrateV2L3[bitrateIdx]
		}
		if bitrate <= 0 {
			off++
			continue
		}
		return float64(len(data)-off) * 8 / float64(bitrate*1000), true
	}
	return 0, false
}

// ValidateAudio validates audio data
func ValidateAudio(audio []byte, maxSize int) error {
	if len(audio) == 0 {
		return fmt.Errorf("audio data is empty")
	}

	if maxSize > 0 && len(audio) > maxSize {
		return fmt.Errorf("audio data too large: %d bytes (max %d)", len(audio), maxSize)
	}

	format := DetectAudioFormat(audio)
	if format == "unknown" {
		return fmt.Errorf("unknown audio format")
	}

	return nil
}

// URL-encoded path handling for file paths
func filePathToURL(path string) string {
	u := url.URL{Path: path}
	return u.String()
}
