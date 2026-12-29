package voice

import (
	"context"
	"encoding/binary"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// buildTestWAV 拼一个合法的 PCM WAV 头 + 指定字节数的负载。
func buildTestWAV(pcmBytes, sampleRate, channels, bits int) []byte {
	byteRate := sampleRate * channels * bits / 8
	blockAlign := channels * bits / 8
	b := make([]byte, 0, 44+pcmBytes)
	b = append(b, []byte("RIFF")...)
	b = binary.LittleEndian.AppendUint32(b, uint32(36+pcmBytes))
	b = append(b, []byte("WAVE")...)
	b = append(b, []byte("fmt ")...)
	b = binary.LittleEndian.AppendUint32(b, 16)
	b = binary.LittleEndian.AppendUint16(b, 1) // PCM
	b = binary.LittleEndian.AppendUint16(b, uint16(channels))
	b = binary.LittleEndian.AppendUint32(b, uint32(sampleRate))
	b = binary.LittleEndian.AppendUint32(b, uint32(byteRate))
	b = binary.LittleEndian.AppendUint16(b, uint16(blockAlign))
	b = binary.LittleEndian.AppendUint16(b, uint16(bits))
	b = append(b, []byte("data")...)
	b = binary.LittleEndian.AppendUint32(b, uint32(pcmBytes))
	b = append(b, make([]byte, pcmBytes)...)
	return b
}

func TestGetAudioDurationWAV(t *testing.T) {
	// 24kHz 单声道 16-bit → byteRate 48000；72000 字节 = 1.5 秒。
	// 旧实现按 176400 算会得到约 0.41 秒（差 3.6 倍）。
	wav := buildTestWAV(72000, 24000, 1, 16)
	got := GetAudioDuration(wav, "wav")
	if math.Abs(got-1.5) > 1e-6 {
		t.Fatalf("duration = %v, want 1.5", got)
	}
}

func TestGetAudioDurationWAVStreamingSize(t *testing.T) {
	// 流式写入的 WAV 把 data size 写成 0：按剩余字节数算。
	wav := buildTestWAV(48000, 24000, 1, 16)
	binary.LittleEndian.PutUint32(wav[40:44], 0)
	got := GetAudioDuration(wav, "wav")
	if math.Abs(got-1.0) > 1e-6 {
		t.Fatalf("duration = %v, want 1.0", got)
	}
}

func TestGetAudioDurationMP3CBR(t *testing.T) {
	// MPEG1 Layer III, bitrate index 9 = 128kbps，首位帧头 0xFF 0xFB 0x90 0x00。
	// 总长 32000 字节按 CBR 计算 = 2.0 秒。
	data := make([]byte, 32000)
	copy(data, []byte{0xFF, 0xFB, 0x90, 0x00})
	got := GetAudioDuration(data, "mp3")
	if math.Abs(got-2.0) > 1e-6 {
		t.Fatalf("duration = %v, want 2.0", got)
	}
}

func TestGetAudioDurationMP3SkipsID3Tag(t *testing.T) {
	// ID3v2 标签长度 100 字节（syncsafe 编码），后面 16000 字节 128kbps 音频 = 1 秒。
	id3 := make([]byte, 10+100)
	copy(id3, []byte("ID3"))
	id3[3] = 4
	id3[6], id3[7], id3[8], id3[9] = 0, 0, 0, 100
	audio := make([]byte, 16000)
	copy(audio, []byte{0xFF, 0xFB, 0x90, 0x00})
	got := GetAudioDuration(append(id3, audio...), "mp3")
	if math.Abs(got-1.0) > 1e-6 {
		t.Fatalf("duration = %v, want 1.0", got)
	}
}

func TestGetAudioDurationUnknownFallsBackToEstimate(t *testing.T) {
	data := make([]byte, 32000)
	got := GetAudioDuration(data, "ogg")
	if math.Abs(got-2.0) > 1e-6 {
		t.Fatalf("fallback duration = %v, want 2.0", got)
	}
}

// DownloadAudio 必须挡住超大响应：Content-Length 超限时不读 body 直接报错。
func TestDownloadAudioRejectsOversizedContentLength(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(MaxAudioDownloadBytes+1))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if _, err := DownloadAudio(context.Background(), srv.URL); err == nil {
		t.Fatal("expected error for oversized audio, got nil")
	}
}

func TestDownloadAudioReadsSmallBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("audio-bytes"))
	}))
	defer srv.Close()

	data, err := DownloadAudio(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("DownloadAudio: %v", err)
	}
	if string(data) != "audio-bytes" {
		t.Fatalf("data = %q", string(data))
	}
}
