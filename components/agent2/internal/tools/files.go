package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	readDefaultLimit = 250
	readMaxLimit     = 250
	readMaxLineBytes = 2000
	readMaxBytes     = 64 * 1024
)

// ReadFileTool returns the read_file tool.
func ReadFileTool(sh *Shell) Tool {
	return &Func{
		Name: "read_file",
		Description: "Read a text file with line numbers. Reads at most 250 lines per call: use `offset` (1-indexed start line) " +
			"and `limit` to page through large files. Prefer grep_search to locate the relevant lines first instead of " +
			"reading whole files. Relative paths resolve against the current working directory.",
		Schema: `{"type":"object","properties":{
"path":{"type":"string","description":"File path (absolute or relative to the current directory)."},
"offset":{"type":"integer","description":"1-indexed line number to start reading from (default 1)."},
"limit":{"type":"integer","description":"Maximum number of lines to read (default and max 250)."}
},"required":["path"]}`,
		NoClamp: true,
		Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a struct {
				Path   string `json:"path"`
				Offset int    `json:"offset"`
				Limit  int    `json:"limit"`
			}
			if err := decode(raw, &a); err != nil {
				return "", err
			}
			if a.Path == "" {
				return "", errors.New("path is required")
			}
			return ReadFile(sh.Resolve(a.Path), a.Offset, a.Limit)
		},
	}
}

// ReadFile returns a numbered window of a file.
func ReadFile(path string, offset, limit int) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		return "", fmt.Errorf("%s is a directory; use list_directory", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	head := make([]byte, 8192)
	n, _ := io.ReadFull(f, head)
	if bytes.IndexByte(head[:n], 0) >= 0 {
		return fmt.Sprintf("%s appears to be a binary file (%d bytes). Inspect it with bash_execute (e.g. `file`, `xxd | head`).", path, st.Size()), nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if st.Size() == 0 {
		return fmt.Sprintf("%s is empty.", path), nil
	}

	if offset < 1 {
		offset = 1
	}
	limit = clampInt(limit, readDefaultLimit, 1, readMaxLimit)

	var b strings.Builder
	r := bufio.NewReaderSize(f, 64*1024)
	lineNo, shown, last := 0, 0, 0
	bytesCapped := false
	for {
		line, err := r.ReadString('\n')
		if line == "" && err != nil {
			break
		}
		lineNo++
		if lineNo >= offset && shown < limit && !bytesCapped {
			line = strings.TrimRight(line, "\r\n")
			if len(line) > readMaxLineBytes {
				line = line[:readMaxLineBytes] + fmt.Sprintf(" … [line truncated, %d bytes]", len(line))
			}
			fmt.Fprintf(&b, "%6d\t%s\n", lineNo, line)
			shown++
			last = lineNo
			if b.Len() > readMaxBytes {
				bytesCapped = true
			}
		}
		if err != nil {
			break
		}
	}
	total := lineNo
	if offset > total {
		return "", fmt.Errorf("offset %d is past the end of the file (%d lines)", offset, total)
	}
	if last < total {
		fmt.Fprintf(&b, "\n[Showing lines %d-%d of %d. Use offset=%d to continue, or grep_search to locate specific code.]", offset, last, total, last+1)
	} else if offset > 1 {
		fmt.Fprintf(&b, "\n[Showing lines %d-%d of %d (end of file).]", offset, last, total)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// WriteFileTool returns the write_file tool.
func WriteFileTool(sh *Shell) Tool { return WriteFileToolWith(sh, nil) }

// WriteFileToolWith returns the write_file tool; guard (optional) vets the
// absolute target path before anything is written.
func WriteFileToolWith(sh *Shell, guard Guard) Tool {
	return &Func{
		Name: "write_file",
		Description: "Create a new file or completely overwrite an existing one. Parent directories are created automatically. " +
			"For changes to existing files prefer replace_file_content.",
		Schema: `{"type":"object","properties":{
"path":{"type":"string","description":"File path (absolute or relative to the current directory)."},
"content":{"type":"string","description":"Full file content."}
},"required":["path","content"]}`,
		Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := decode(raw, &a); err != nil {
				return "", err
			}
			if a.Path == "" {
				return "", errors.New("path is required")
			}
			p := sh.Resolve(a.Path)
			if err := guard.Check(p); err != nil {
				return "", err
			}
			_, statErr := os.Stat(p)
			if err := WriteFileAtomic(p, []byte(a.Content)); err != nil {
				return "", err
			}
			verb := "Updated"
			if os.IsNotExist(statErr) {
				verb = "Created"
			}
			return fmt.Sprintf("%s %s (%d bytes, %d lines).", verb, p, len(a.Content), countLines(a.Content)), nil
		},
	}
}

// WriteFileAtomic writes data via a temp file + rename, preserving the
// existing file mode.
func WriteFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		if st.IsDir() {
			return fmt.Errorf("%s is a directory", path)
		}
		mode = st.Mode().Perm()
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ReplaceTool returns the replace_file_content tool.
func ReplaceTool(sh *Shell) Tool { return ReplaceToolWith(sh, nil) }

// ReplaceToolWith returns the replace_file_content tool; guard (optional)
// vets the absolute target path before the file is changed.
func ReplaceToolWith(sh *Shell, guard Guard) Tool {
	return &Func{
		Name: "replace_file_content",
		Description: "Replace an exact block of text in a file without rewriting the whole file. `target_block` must match the " +
			"file content exactly (including whitespace and indentation) and must occur exactly once; include enough " +
			"surrounding lines to make it unique. Read the file first to copy the exact text.",
		Schema: `{"type":"object","properties":{
"path":{"type":"string","description":"File path (absolute or relative to the current directory)."},
"target_block":{"type":"string","description":"Exact existing text to replace (must be unique in the file)."},
"replacement":{"type":"string","description":"New text to put in its place."}
},"required":["path","target_block","replacement"]}`,
		Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a struct {
				Path        string `json:"path"`
				TargetBlock string `json:"target_block"`
				Replacement string `json:"replacement"`
			}
			if err := decode(raw, &a); err != nil {
				return "", err
			}
			if a.Path == "" {
				return "", errors.New("path is required")
			}
			p := sh.Resolve(a.Path)
			if err := guard.Check(p); err != nil {
				return "", err
			}
			return ReplaceInFile(p, a.TargetBlock, a.Replacement)
		},
	}
}

// ReplaceInFile replaces the single occurrence of target with replacement.
func ReplaceInFile(path, target, replacement string) (string, error) {
	if target == "" {
		return "", errors.New("target_block is empty; use write_file to create or overwrite files")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	content := string(data)

	count := strings.Count(content, target)
	// Tolerate LF-vs-CRLF mismatches between the model and the file.
	if count == 0 && strings.Contains(content, "\r\n") && !strings.Contains(target, "\r\n") {
		crlf := strings.ReplaceAll(target, "\n", "\r\n")
		if c := strings.Count(content, crlf); c > 0 {
			target, count = crlf, c
			replacement = strings.ReplaceAll(replacement, "\n", "\r\n")
		}
	}
	switch {
	case count == 0:
		return "", fmt.Errorf("target_block not found in %s. Check exact whitespace/indentation and re-read the file with read_file before retrying", path)
	case count > 1:
		return "", fmt.Errorf("target_block matches %d times in %s; include more surrounding context so it matches exactly once", count, path)
	}
	idx := strings.Index(content, target)
	updated := content[:idx] + replacement + content[idx+len(target):]
	if err := WriteFileAtomic(path, []byte(updated)); err != nil {
		return "", err
	}
	startLine := strings.Count(content[:idx], "\n") + 1
	endLine := startLine + max(countLines(replacement)-1, 0)
	return fmt.Sprintf("Replaced 1 occurrence in %s (now lines %d-%d).", path, startLine, endLine), nil
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}
