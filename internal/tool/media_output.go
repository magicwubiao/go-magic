package tool

// media_output.go — 媒体产物的统一落盘工具。
//
// 项目铁律：文件一律 temp+rename 原子写。图片 / 语音 / 缓存图片这些产物
// 如果直接 os.WriteFile，进程中途被杀或磁盘写满时会留下半截文件，而调用方
// 已经拿到了路径（"生成了但打不开"）。同目录临时文件 + rename 保证目标路径
// 要么是旧文件、要么是完整的新文件。

import (
	"fmt"
	"os"
	"path/filepath"
)

// writeMediaFileAtomic 把 data 原子写入 path（先写同目录临时文件再 rename）。
//
// 权限保持调用方给的 perm（rename 会保留临时文件的权限，所以这里显式 Chmod）。
// 任一环节失败都会清掉临时文件并返回错误，不吞错。
func writeMediaFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	// os.CreateTemp 只负责创建，不负责建目录：调用方通常已经 MkdirAll，
	// 但这里再兜一次，避免"保存成功但写到不存在的目录"。
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".media_tmp_*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return fmt.Errorf("rename temp file into place: %w", err)
	}
	return nil
}
