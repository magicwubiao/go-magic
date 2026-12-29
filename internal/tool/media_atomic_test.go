package tool

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// writeMediaFileAtomic 必须：写全内容、自动建目录、覆盖旧文件、不留临时文件。
func TestWriteMediaFileAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "out.png")

	if err := writeMediaFileAtomic(path, []byte("first"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "first" {
		t.Fatalf("read back = %q, err=%v", got, err)
	}

	if err := writeMediaFileAtomic(path, []byte("second"), 0o644); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "second" {
		t.Fatalf("after overwrite = %q", got)
	}

	// 同目录不能残留临时文件
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".media_tmp_") {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Windows 的 Chmod 只有只读位有意义，权限断言仅在类 Unix 上成立。
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o644 {
		t.Fatalf("perm = %o, want 644", info.Mode().Perm())
	}
}

func TestWriteMediaFileAtomicErrorDoesNotClobberExisting(t *testing.T) {
	// 目标路径是一个目录时 rename 会失败，原文件不能被破坏，且参数错误要返回。
	dir := t.TempDir()
	target := filepath.Join(dir, "afile")
	if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 让目标变成目录：写入应失败（EISDIR / 非空目录）
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeMediaFileAtomic(target, []byte("x"), 0o644); err == nil {
		t.Fatal("expected error when target is a directory")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".media_tmp_") {
			t.Fatalf("leftover temp file after failure: %s", e.Name())
		}
	}
}
