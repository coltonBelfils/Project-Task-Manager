// Package projpath resolves filesystem paths to ptm projects.
package projpath

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"ptm/internal/model"
)

// MarkerFileName is the file in a directory that names its ptm project.
const MarkerFileName = ".ptm-project"

// CanonicalPath resolves symlinks and cleans an absolute filesystem path.
func CanonicalPath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", nil
	}
	expanded, err := ExpandHome(p)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		// Path may not exist yet; return cleaned abs path.
		return filepath.Clean(abs), nil
	}
	return filepath.Clean(resolved), nil
}

// Resolve returns p as an absolute path with symlinks resolved, as far down as it exists: a file
// or directory that is not there yet, or no longer, still compares equal however it is named.
func Resolve(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return real
		}
	}
}

// DetectProjectFromCWD walks up from cwd looking for a .ptm-project marker file
// or the deepest project whose RootPath is a prefix of cwd.
func DetectProjectFromCWD(cwd string, projects []model.Project) *model.Project {
	if len(projects) == 0 || strings.TrimSpace(cwd) == "" {
		return nil
	}
	canonCWD, err := CanonicalPath(cwd)
	if err != nil {
		return nil
	}

	// 1. Check .ptm-project marker files walking upward.
	dir := canonCWD
	for {
		marker := filepath.Join(dir, MarkerFileName)
		if data, err := os.ReadFile(marker); err == nil {
			token := strings.TrimSpace(string(data))
			if token != "" {
				for i := range projects {
					if projects[i].Archived {
						continue
					}
					if strings.EqualFold(projects[i].Key, token) || strings.EqualFold(projects[i].Slug, token) {
						return &projects[i]
					}
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	// 2. Match against RootPath, preferring the deepest (longest) matching path.
	var best *model.Project
	bestLen := -1
	for i := range projects {
		p := &projects[i]
		if p.Archived || strings.TrimSpace(p.RootPath) == "" {
			continue
		}
		canonRoot, err := CanonicalPath(p.RootPath)
		if err != nil || canonRoot == "" {
			continue
		}
		if isPathWithin(canonCWD, canonRoot) && len(canonRoot) > bestLen {
			best = p
			bestLen = len(canonRoot)
		}
	}
	return best
}

func isPathWithin(path, root string) bool {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		if strings.EqualFold(path, root) {
			return true
		}
		lowerPath := strings.ToLower(path)
		lowerRoot := strings.ToLower(root)
		if root == string(filepath.Separator) {
			return strings.HasPrefix(lowerPath, lowerRoot)
		}
		return strings.HasPrefix(lowerPath, lowerRoot+string(filepath.Separator))
	}
	if path == root {
		return true
	}
	if root == string(filepath.Separator) {
		return strings.HasPrefix(path, root)
	}
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

// ExpandHome replaces a leading ~ in p with the home directory.
func ExpandHome(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}
