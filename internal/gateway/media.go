package gateway

import (
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/magicwubiao/go-magic/pkg/config"
)

// saveMedia saves media data to disk and returns the file path.
// Writes through a same-directory temp file + rename so a crash mid-write
// never leaves a truncated media file at the final path; errors are logged
// instead of silently discarded.
func saveMedia(data []byte, msgID, platform, mediaType, ext string) string {
	dir := filepath.Join(config.GetMagicHome(), platform, "media", mediaType)
	if err := os.MkdirAll(dir, 0755); err != nil {
		log.Printf("[gateway] saveMedia: create dir %s: %v", dir, err)
		return ""
	}

	filename := fmt.Sprintf("%s_%s.%s", msgID, mediaType, ext)
	path := filepath.Join(dir, filename)
	tmp, err := os.CreateTemp(dir, ".media_tmp_*")
	if err != nil {
		log.Printf("[gateway] saveMedia: create temp file: %v", err)
		return ""
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		log.Printf("[gateway] saveMedia: write %s: %v", path, err)
		return ""
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		log.Printf("[gateway] saveMedia: close temp %s: %v", tmpPath, err)
		return ""
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		log.Printf("[gateway] saveMedia: rename to %s: %v", path, err)
		return ""
	}
	return path
}

// getMediaDir returns the media directory for a platform
func getMediaDir(platform, mediaType string) string {
	return filepath.Join(config.GetMagicHome(), platform, "media", mediaType)
}

// ensureMediaDir ensures the media directory exists
func ensureMediaDir(platform, mediaType string) error {
	dir := getMediaDir(platform, mediaType)
	return os.MkdirAll(dir, 0755)
}
