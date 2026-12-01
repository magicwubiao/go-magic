package tool

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ============================================================================
// List Files Tool
// ============================================================================

type ListFilesTool struct{}

func (t *ListFilesTool) Name() string {
	return "list_files"
}

func (t *ListFilesTool) Description() string {
	return "List files and directories in a specified path"
}

func (t *ListFilesTool) Schema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"path": map[string]interface{}{
				"type":        "string",
				"description": "The directory path to list",
				"default":     ".",
			},
			"pattern": map[string]interface{}{
				"type":        "string",
				"description": "Glob pattern to filter files (optional)",
			},
			"include_hidden": map[string]interface{}{
				"type":        "boolean",
				"description": "Include hidden files",
				"default":     false,
			},
		},
		// Note: required is omitted when empty since all params are optional
	}
}

func (t *ListFilesTool) Execute(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	path := "."
	if p, ok := args["path"].(string); ok {
		path = p
	}

	includeHidden := false
	if h, ok := args["include_hidden"].(bool); ok {
		includeHidden = h
	}
	pattern, _ := args["pattern"].(string)
	if pattern != "" {
		if _, err := filepath.Match(pattern, ""); err != nil {
			return nil, fmt.Errorf("invalid file pattern %q: %w", pattern, err)
		}
	}

	absPath, err := resolvePath(ctx, path)
	if err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read directory: %w", err)
	}

	var files []map[string]interface{}
	for _, entry := range entries {
		// Skip hidden files unless requested
		if !includeHidden && strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if pattern != "" {
			matched, _ := filepath.Match(pattern, entry.Name()) // validated above
			if !matched {
				continue
			}
		}

		info, _ := entry.Info()
		fileInfo := map[string]interface{}{
			"name":   entry.Name(),
			"is_dir": entry.IsDir(),
			"size":   0,
		}
		if info != nil {
			fileInfo["size"] = info.Size()
		}
		files = append(files, fileInfo)
	}

	return map[string]interface{}{
		"path":  absPath,
		"count": len(files),
		"files": files,
	}, nil
}

// ============================================================================
// Search In Files Tool (fix: expose use_regex and pass through to file_search)
// ============================================================================

type SearchInFilesTool struct{}

func (t *SearchInFilesTool) Name() string {
	return "search_in_files"
}

func (t *SearchInFilesTool) Description() string {
	return "Search for a pattern in file contents. Supports both plain text and regular expressions (set use_regex=true for regex). " +
		"Returns matching lines with optional context. The pattern is matched literally unless use_regex=true, lines are matched " +
		"individually (so ^/$ anchor per line), and LF/CRLF/lone-CR endings are all handled. When nothing matches, the result " +
		"carries a hint describing the options that were actually applied. " +
		"Regex dialect is Go RE2: lookahead/lookbehind ((?=), (?!), (?<=)) and backreferences (\\1) are NOT supported — " +
		"express those constraints with plain alternation or a second plain-text search instead."
}

func (t *SearchInFilesTool) Schema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"pattern": map[string]interface{}{
				"type":        "string",
				"description": "The search pattern (plain text or regex when use_regex=true)",
			},
			"path": map[string]interface{}{
				"type":        "string",
				"description": "Directory or file path to search in",
				"default":     ".",
			},
			"file_pattern": map[string]interface{}{
				"type": "string",
				"description": "File glob to filter by, matched against the file name and the path relative to `path`. " +
					"Supports '*.go' (any depth), 'sub/*.go', '**/*.go' and '{a,b}' brace groups (e.g. '*.{go,md}').",
				"default": "*",
			},
			"use_regex": map[string]interface{}{
				"type":        "boolean",
				"description": "Treat pattern as a regular expression instead of plain text. Enables alternation (a|b), anchors (^...$), character classes ([a-z]), etc. When false the pattern is matched literally, so 'a|b' looks for the 4 characters 'a|b'.",
				"default":     false,
			},
			"case_sensitive": map[string]interface{}{
				"type":        "boolean",
				"description": "Case sensitive search (default false = case-insensitive)",
				"default":     false,
			},
			"whole_word": map[string]interface{}{
				"type": "boolean",
				"description": "Match whole word only (word boundaries). Boundaries are only added on sides that start/end " +
					"with a word character, so patterns like '@foo' remain usable.",
				"default": false,
			},
			"context_lines": map[string]interface{}{
				"type":        "number",
				"description": "Number of lines of context before/after each match",
				"default":     0,
			},
			"max_results": map[string]interface{}{
				"type":        "number",
				"description": "Maximum number of matches to return",
				"default":     100,
			},
		},
		"required": []string{"pattern"},
	}
}

func (t *SearchInFilesTool) Execute(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	pattern := paramString(args, "pattern")
	if pattern == "" {
		return nil, fmt.Errorf("pattern argument is required")
	}

	searchPath := paramString(args, "path")
	if searchPath == "" {
		searchPath = "."
	}

	filePattern := paramString(args, "file_pattern")
	if filePattern == "" {
		filePattern = "*"
	}

	// 一律走参数强转助手。旧实现用 .(bool)/.(float64) 直接断言，参数不是
	// 该具体类型时就静默回落默认值：context_lines 传成 int、max_results 传成
	// json.Number、use_regex 传成 "true" 都会被无声吃掉，表现为"某些模式
	// 莫名其妙搜不到"，且结果里看不出任何异常。
	useRegex := paramBool(args, "use_regex", false)
	caseSensitive := paramBool(args, "case_sensitive", false)
	wholeWord := paramBool(args, "whole_word", false)

	contextLines := 0
	if v := paramInt(args, "context_lines"); v > 0 {
		contextLines = v
	}

	maxResults := 100
	if v := paramInt(args, "max_results"); v > 0 {
		maxResults = v
	}

	// Use the advanced file_search tool for actual implementation,
	// passing through all regex-related options.
	searcher := &FileSearchTool{}
	return searcher.Execute(ctx, map[string]interface{}{
		"pattern":        pattern,
		"path":           searchPath,
		"file_pattern":   filePattern,
		"use_regex":      useRegex,
		"case_sensitive": caseSensitive,
		"whole_word":     wholeWord,
		"context_lines":  contextLines,
		"max_results":    maxResults,
	})
}

// ============================================================================
// Read File Tool (Enhanced: explicit line offset/limit + large-file pagination)
// ============================================================================

type ReadFileTool struct{}

func (t *ReadFileTool) Name() string {
	return "read_file"
}

func (t *ReadFileTool) Description() string {
	return "Read a file. Use offset (1-based line number) and limit (max lines) to read a specific range -- required for large files, since results are truncated when too long. If the content is truncated, continue reading with offset = last shown line + 1."
}

func (t *ReadFileTool) Schema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"path": map[string]interface{}{
				"type":        "string",
				"description": "The path to the file to read",
			},
			"limit": map[string]interface{}{
				"type":        "number",
				"description": "Maximum number of lines to read (default: all lines)",
			},
			"offset": map[string]interface{}{
				"type":        "number",
				"description": "Line number to start reading from (1-based, default: 1 = beginning of file)",
			},
		},
		"required": []string{"path"},
	}
}

func (t *ReadFileTool) Execute(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	path, ok := args["path"].(string)
	if !ok {
		return nil, fmt.Errorf("path argument is required")
	}

	absPath, err := resolvePath(ctx, path)
	if err != nil {
		return nil, err
	}

	// Handle offset and limit (1-based offset)
	offset := 0 // 0-based index into lines
	limit := 0

	if v := paramInt(args, "offset"); v > 0 {
		offset = v - 1 // Convert to 0-based
	}
	if v := paramInt(args, "limit"); v > 0 {
		limit = v
	}

	// Stream the file line by line instead of os.ReadFile: memory use is
	// bounded by the returned window, not by the file size, so multi-GB
	// logs no longer load entirely into RAM just to read 100 lines.
	f, err := os.Open(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}
	defer f.Close()

	const maxLineBytes = 4 * 1024 * 1024 // 4MB per line guard
	scanner := bufio.NewScanner(bufio.NewReaderSize(f, 256*1024))
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
	// Keep trailing \r on CRLF files: previous os.ReadFile+strings.Split
	// semantics preserved them, and file_edit's verbatim old_content
	// matching depends on read_file returning the exact bytes.
	endedWithNewline := false
	scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if atEOF && len(data) == 0 {
			return 0, nil, nil
		}
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			endedWithNewline = true
			return i + 1, data[:i], nil
		}
		if atEOF {
			endedWithNewline = false
			return len(data), data, nil
		}
		return 0, nil, nil
	})

	var (
		lines      []string
		totalLines int
	)
	for scanner.Scan() {
		totalLines++
		if totalLines > offset && (limit <= 0 || len(lines) < limit) {
			lines = append(lines, scanner.Text())
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, fmt.Errorf("file contains a line longer than %d MB; split the file or use a different tool", maxLineBytes/(1024*1024))
		}
		return nil, fmt.Errorf("failed to read file: %w", err)
	}

	// 记录"该写者已看到这个版本"，供后续 write_file 的丢弃更新检测使用。
	// 放在偏移越界判断之前：即使本次只读到空窗口，看到的仍是这个文件版本。
	noteFileSeen(ctx, absPath)

	// If offset is beyond the file, return a clear message instead of
	// silently falling back to the beginning of the file.
	if offset > 0 && offset >= totalLines {
		return map[string]interface{}{
			"path":      absPath,
			"total":     totalLines,
			"read":      0,
			"offset":    offset,
			"content":   "",
			"type":      detectFileType(absPath, strings.Join(lines, "\n")),
			"note":      fmt.Sprintf("offset %d is beyond the end of file (total %d lines)", offset+1, totalLines),
			"truncated": false,
		}, nil
	}

	readContent := strings.Join(lines, "\n")
	if len(lines) > 0 {
		lastReturnedLine := offset + len(lines)
		if lastReturnedLine < totalLines || (lastReturnedLine == totalLines && endedWithNewline) {
			readContent += "\n"
		}
	}

	// Guard against silent agent-level truncation: when the caller did not
	// pass limit, the agent truncates oversized tool results (~50K chars)
	// WITHOUT any truncation signal, so the model believes it saw the whole
	// file. Cap the window here, flag it, and tell the model how to continue.
	const maxNoLimitChars = 48000
	if limit <= 0 && len([]rune(readContent)) > maxNoLimitChars {
		// rune 边界安全截断，避免切断多字节字符产生乱码
		runes := []rune(readContent)
		cut := string(runes[:maxNoLimitChars])
		if idx := strings.LastIndexByte(cut, '\n'); idx > 0 {
			cut = cut[:idx]
		}
		shownLines := strings.Count(cut, "\n") + 1
		readContent = cut
		lines = lines[:shownLines]
	}

	// Track whether the caller's requested range covers the whole file.
	// If the caller did not pass offset (started at line 1) and the
	// returned range is shorter than the file, the result was truncated
	// by the request -- signal that reading should continue via offset.
	truncated := limit > 0 && offset+limit < totalLines
	if limit <= 0 && len(readContent) > 0 {
		// no-limit path: truncated when we did not return all lines
		truncated = len(lines) < totalLines
	}

	result := map[string]interface{}{
		"path":      absPath,
		"total":     totalLines,
		"read":      len(lines),
		"offset":    offset,
		"firstLine": offset + 1,
		"content":   readContent,
		"type":      detectFileType(absPath, readContent),
		"truncated": truncated,
	}

	// If truncated and the caller did not specify offset, add a hint so
	// the model knows to continue from the next chunk.
	if truncated && offset == 0 {
		result["note"] = fmt.Sprintf("file has %d lines; only the first %d lines were returned. Continue reading with offset=%d to get the rest.", totalLines, len(lines), len(lines)+1)
	}

	return result, nil
}

func detectFileType(path, content string) string {
	ext := strings.ToLower(filepath.Ext(path))

	switch ext {
	case ".go":
		return "go source"
	case ".py":
		return "python source"
	case ".js", ".jsx":
		return "javascript"
	case ".ts", ".tsx":
		return "typescript"
	case ".json":
		return "json"
	case ".md", ".markdown":
		return "markdown"
	case ".html", ".htm":
		return "html"
	case ".css":
		return "css"
	case ".sql":
		return "sql"
	case ".sh", ".bash":
		return "shell script"
	case ".yaml", ".yml":
		return "yaml"
	case ".toml":
		return "toml"
	default:
		if strings.HasPrefix(content, "#!/bin") {
			return "shell script"
		}
		if strings.HasPrefix(content, "{") || strings.HasPrefix(content, "[") {
			return "possibly json"
		}
		return "text"
	}
}

// ============================================================================
// Write File Tool (Enhanced)
// ============================================================================

type WriteFileTool struct{}

func (t *WriteFileTool) Name() string {
	return "write_file"
}

func (t *WriteFileTool) Description() string {
	return "Write or create a file with the given content. " +
		"Replaces the WHOLE file. If the file changed on disk since you last read or wrote it, " +
		"the write is refused (lost-update protection) — read_file the path and retry, or use file_edit " +
		"for a targeted change that matches exact text."
}

func (t *WriteFileTool) Schema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"path": map[string]interface{}{
				"type":        "string",
				"description": "The path to the file to write",
			},
			"content": map[string]interface{}{
				"type":        "string",
				"description": "The content to write",
			},
			"append": map[string]interface{}{
				"type":        "boolean",
				"description": "Append to existing file instead of overwriting",
				"default":     false,
			},
		},
		"required": []string{"path", "content"},
	}
}

func (t *WriteFileTool) Execute(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	path, ok := args["path"].(string)
	if !ok {
		return nil, fmt.Errorf("path argument is required")
	}

	content, ok := args["content"].(string)
	if !ok {
		return nil, fmt.Errorf("content argument is required")
	}

	absPath, err := resolvePath(ctx, path)
	if err != nil {
		return nil, err
	}

	security := FileSecurityFromContext(ctx)

	appendMode := paramBool(args, "append", false)

	// 整文件覆盖：与 file_edit 共用同一把按路径的锁，把"检查冲突 + 写入"变成
	// 一个临界区，否则两个并发 write_file 之间的检查和写入仍会互相穿透。
	// append 是纯追加，不会抹掉别人的改动，不需要冲突检查。
	if !appendMode {
		unlock := lockFileEditPath(absPath)
		defer unlock()
		if cerr := checkWriteConflict(ctx, absPath); cerr != nil {
			return nil, cerr
		}
	}

	// 新建文件使用 0644（常规用户文件的默认权限）。security.DefaultFileMode 是
	// 面向私有数据（如 todo 存储）的 0600，不适合普通工作区文件，这里不再沿用。
	// 已存在的文件沿用其原有权限（见下方 Stat 分支）。
	const newFileMode os.FileMode = 0644
	fileMode := newFileMode
	var existingSize int64
	if info, statErr := os.Stat(absPath); statErr == nil {
		fileMode = info.Mode().Perm()
		existingSize = info.Size()
	} else if !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("failed to stat target file: %w", statErr)
	}

	if security.MaxFileSizeKB > 0 {
		newSize := int64(len(content))
		if appendMode {
			newSize += existingSize
		}
		maxSize := int64(security.MaxFileSizeKB) * 1024
		if newSize > maxSize {
			return nil, fmt.Errorf("file size %d bytes exceeds maximum allowed size of %d KB", newSize, security.MaxFileSizeKB)
		}
	}

	dir := filepath.Dir(absPath)
	dirMode := security.DefaultDirMode
	if dirMode == 0 {
		dirMode = 0700
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return nil, fmt.Errorf("failed to create directory: %w", err)
	}

	var err2 error
	if appendMode {
		f, ferr := os.OpenFile(absPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, fileMode)
		if ferr != nil {
			err2 = ferr
		} else {
			if _, werr := f.Write([]byte(content)); werr != nil {
				err2 = werr
			}
			if cerr := f.Close(); cerr != nil && err2 == nil {
				err2 = cerr
			}
		}
	} else {
		err2 = atomicWriteFile(absPath, []byte(content), fileMode)
	}

	if err2 != nil {
		return nil, fmt.Errorf("failed to write file: %w", err2)
	}

	info, err := os.Stat(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to stat written file: %w", err)
	}

	// 更新租约与"本写者已见版本"，否则本写者紧接着的下一次覆盖会被自己误判。
	noteFileWritten(ctx, absPath)

	// 行数口径与 read_file / batch_read / file_edit 统一：末尾换行只是
	// 最后一行的结束符，不额外算一行。此前 strings.Count("\n")+1 会让
	// "a\nb\n" 报 3 行，而读取同一文件的工具都报 2。
	lineCount := countContentLines(normalizeLineEndings(content))
	result := map[string]interface{}{
		"success": true,
		"path":    absPath,
		"bytes":   len(content),
		"lines":   lineCount,
		"size":    info.Size(),
	}

	// Post-write lint (non-blocking)
	if issues, _ := LintFile(absPath); len(issues) > 0 {
		result["lint_warning"] = fmt.Sprintf("Lint issues found:\n%s", strings.Join(issues, "\n"))
	}

	return result, nil
}

// ============================================================================
// Batch Helper: Convert JSON results to readable format
// ============================================================================

func jsonPrettyPrint(v interface{}) string {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(data)
}
