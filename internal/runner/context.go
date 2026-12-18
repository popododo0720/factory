package runner

import (
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	EnvContextPath       = "FACTORY_CONTEXT_PATH"
	maxContextFileBytes  = 16 * 1024
	maxContextTotalBytes = 48 * 1024
)

var contextFiles = []string{
	"ARCHITECTURE.md",
	"SPEC.md",
	"PITFALLS.md",
	"MITIGATIONS.md",
}

func buildContextInstructions(workspace, scope, base string) string {
	if strings.TrimSpace(workspace) == "" {
		return base
	}
	root := filepath.Clean(workspace)
	dirs := contextDirs(root, scope)
	remaining := maxContextTotalBytes
	var sections []string
	for _, dir := range dirs {
		for _, name := range contextFiles {
			if remaining <= 0 {
				break
			}
			full := filepath.Join(dir, name)
			info, err := os.Lstat(full)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			data, err := os.ReadFile(full)
			if err != nil {
				continue
			}
			text := strings.TrimSpace(string(data))
			if text == "" {
				continue
			}
			limit := min(maxContextFileBytes, remaining)
			body := truncateUTF8(text, limit)
			remaining -= len(body)
			rel, err := filepath.Rel(root, full)
			if err != nil {
				rel = name
			}
			sections = append(sections, "## "+filepath.ToSlash(rel)+"\n"+body)
		}
	}
	if len(sections) == 0 {
		return base
	}
	prefix := "# Factory Context Memory\n\n" + strings.Join(sections, "\n\n")
	if base == "" {
		return prefix
	}
	return prefix + "\n\n" + base
}

func contextDirs(root, scope string) []string {
	dirs := []string{root}
	cleanScope := strings.TrimSpace(scope)
	if cleanScope == "" || filepath.IsAbs(cleanScope) {
		return dirs
	}
	cleanScope = filepath.ToSlash(filepath.Clean(cleanScope))
	if cleanScope == "." || cleanScope == ".." || strings.HasPrefix(cleanScope, "../") {
		return dirs
	}
	cur := root
	for _, part := range strings.Split(cleanScope, "/") {
		if part == "" || part == "." || part == ".." {
			continue
		}
		cur = filepath.Join(cur, part)
		dirs = append(dirs, cur)
	}
	return dirs
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const suffix = "\n[truncated]"
	if maxBytes <= len(suffix) {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut]
	}
	cut := maxBytes - len(suffix)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimRight(s[:cut], " \t\r\n") + suffix
}
