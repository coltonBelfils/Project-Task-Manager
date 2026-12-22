package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

const (
	conflictContextLines   = 3
	maxConflictHunkLines   = 120
	maxConflictHunkBytes   = 4 * 1024
	maxConflictPacketBytes = 24 * 1024
	maxConflictReadBytes   = 1 << 20 // 1 MiB per conflicted file
	maxLandedCommits       = 20
)

var (
	taskKeyPattern = regexp.MustCompile(`\b[A-Z][A-Z0-9]{1,9}-[0-9]+\b`)
	extraRedactREs = []*regexp.Regexp{
		regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{8,}`),
		regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:TOKEN|SECRET|PASSWORD|API_KEY|APIKEY))\s*[=:]\s*\S+`),
	}
)

// ConflictHunk holds one conflict block with surrounding context lines.
type ConflictHunk struct {
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Content   string `json:"content"`
}

// ConflictFile describes one conflicted path and its extracted conflict hunks.
type ConflictFile struct {
	Path      string         `json:"path"`
	Status    string         `json:"status"`
	Hunks     []ConflictHunk `json:"hunks,omitempty"`
	Truncated bool           `json:"truncated,omitempty"`
}

// LandedCommit summarizes a commit that landed on the parent branch since the branch base.
type LandedCommit struct {
	SHA        string `json:"sha"`
	Subject    string `json:"subject"`
	Author     string `json:"author,omitempty"`
	TaskKey    string `json:"task_key,omitempty"`
	TaskTitle  string `json:"task_title,omitempty"`
	Resolution string `json:"resolution,omitempty"`
}

// ConflictPacket gives an agent compact context needed to resolve merge conflicts cleanly.
type ConflictPacket struct {
	Branch        string         `json:"branch"`
	ParentBranch  string         `json:"parent_branch"`
	WorktreePath  string         `json:"worktree_path"`
	BaseCommit    string         `json:"base_commit,omitempty"`
	TargetCommit  string         `json:"target_commit,omitempty"`
	Files         []ConflictFile `json:"files"`
	LandedCommits []LandedCommit `json:"landed_commits,omitempty"`
	Summary       string         `json:"summary"`
}

func (p *ConflictPacket) paths() []string {
	out := make([]string, len(p.Files))
	for i, f := range p.Files {
		out[i] = f.Path
	}
	return out
}

// TaskResolutionInfo carries a task's title and resolution for conflict context.
type TaskResolutionInfo struct {
	Key        string `json:"key"`
	Title      string `json:"title"`
	Status     string `json:"status,omitempty"`
	Resolution string `json:"resolution,omitempty"`
}

// TaskContextClient looks up ptm task resolutions referenced by landed commits.
type TaskContextClient interface {
	TaskResolutions(ctx context.Context, keys []string) (map[string]TaskResolutionInfo, error)
}

// buildConflictPacket describes the merge in progress in worktreePath. staged are files to
// include that git does not list as conflicted (any more).
func (e *Engine) buildConflictPacket(
	ctx context.Context,
	worktreePath string,
	branch string,
	parentBranch string,
	baseSHA string,
	targetSHA string,
	lookup TaskContextClient,
	staged ...string,
) (*ConflictPacket, error) {
	out, stderr, err := e.run(ctx, worktreePath, 0, nil, "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return nil, &Error{
			Code:    ErrGitCommand,
			Message: "failed to inspect merge conflicts",
			Stderr:  stderr,
			Err:     err,
		}
	}
	_, _, _, conflicted, conflictCodes := parseStatusPorcelainZDetails(out)
	for _, rel := range staged {
		if !slices.Contains(conflicted, rel) {
			conflicted = append(conflicted, rel)
		}
	}
	sort.Strings(conflicted)

	if strings.TrimSpace(baseSHA) == "" {
		if mbOut, _, mbErr := e.run(ctx, worktreePath, 0, nil, "merge-base", "HEAD", "MERGE_HEAD"); mbErr == nil {
			baseSHA = strings.TrimSpace(mbOut)
		}
	}
	if strings.TrimSpace(targetSHA) == "" {
		if mhOut, _, mhErr := e.run(ctx, worktreePath, 0, nil, "rev-parse", "--verify", "--quiet", "MERGE_HEAD"); mhErr == nil {
			targetSHA = strings.TrimSpace(mhOut)
		}
	}

	budget := maxConflictPacketBytes
	files := make([]ConflictFile, 0, len(conflicted))
	for _, rel := range conflicted {
		cf := ConflictFile{
			Path:   rel,
			Status: conflictCodes[rel],
		}
		if cf.Status == "" {
			cf.Status = "UU"
		}
		data, readErr := readLimitedFile(filepath.Join(worktreePath, filepath.FromSlash(rel)), maxConflictReadBytes)
		if readErr == nil && data != nil {
			probeLen := min(len(data), 8192)
			if bytes.IndexByte(data[:probeLen], 0) >= 0 {
				cf.Truncated = true
			} else {
				hunks, used, trunc := extractConflictHunks(data, budget)
				cf.Hunks = hunks
				cf.Truncated = trunc
				budget -= used
				if budget < 0 {
					budget = 0
				}
			}
		} else if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			cf.Truncated = true
		}
		files = append(files, cf)
	}

	landed := e.collectLandedCommits(ctx, worktreePath, baseSHA, targetSHA, lookup)
	return &ConflictPacket{
		Branch:        branch,
		ParentBranch:  parentBranch,
		WorktreePath:  worktreePath,
		BaseCommit:    baseSHA,
		TargetCommit:  targetSHA,
		Files:         files,
		LandedCommits: landed,
		Summary:       formatConflictSummary(branch, parentBranch, files, landed),
	}, nil
}

func (e *Engine) collectLandedCommits(
	ctx context.Context,
	worktreePath string,
	baseSHA string,
	targetSHA string,
	lookup TaskContextClient,
) []LandedCommit {
	if baseSHA == "" || targetSHA == "" || baseSHA == targetSHA {
		return nil
	}
	logOut, _, err := e.run(
		ctx,
		worktreePath,
		0,
		nil,
		"log",
		"--no-merges",
		fmt.Sprintf("--max-count=%d", maxLandedCommits),
		"--format=%h%x1f%an%x1f%s",
		baseSHA+".."+targetSHA,
	)
	if err != nil {
		return nil
	}

	var commits []LandedCommit
	var uniqueKeys []string
	seenKeys := make(map[string]bool)
	commitKeys := make([][]string, 0)

	for _, rawLine := range strings.Split(strings.TrimRight(logOut, "\r\n"), "\n") {
		if rawLine == "" {
			continue
		}
		parts := strings.SplitN(rawLine, "\x1f", 3)
		if len(parts) < 3 {
			continue
		}
		sha := strings.TrimSpace(parts[0])
		author := strings.TrimSpace(parts[1])
		subject := strings.TrimSpace(parts[2])
		keys := taskKeyPattern.FindAllString(subject, -1)
		lc := LandedCommit{
			SHA:     sha,
			Subject: subject,
			Author:  author,
		}
		if len(keys) > 0 {
			lc.TaskKey = keys[0]
		}
		for _, k := range keys {
			if !seenKeys[k] {
				seenKeys[k] = true
				uniqueKeys = append(uniqueKeys, k)
			}
		}
		commits = append(commits, lc)
		commitKeys = append(commitKeys, keys)
	}

	if lookup == nil || len(uniqueKeys) == 0 || len(commits) == 0 {
		return commits
	}
	resMap, err := lookup.TaskResolutions(ctx, uniqueKeys)
	if err != nil || len(resMap) == 0 {
		return commits
	}
	for i := range commits {
		for _, k := range commitKeys[i] {
			if info, ok := resMap[k]; ok {
				commits[i].TaskKey = info.Key
				if commits[i].TaskKey == "" {
					commits[i].TaskKey = k
				}
				commits[i].TaskTitle = info.Title
				commits[i].Resolution = info.Resolution
				break
			}
		}
	}
	return commits
}

func formatConflictSummary(branch, parentBranch string, files []ConflictFile, landed []LandedCommit) string {
	names := make([]string, 0, min(len(files), 5))
	for i, f := range files {
		if i == 5 {
			names = append(names, fmt.Sprintf("and %d more", len(files)-i))
			break
		}
		names = append(names, f.Path)
	}
	msg := fmt.Sprintf("Merge conflict merging %s into %s: %d conflicted file(s)", parentBranch, branch, len(files))
	if len(names) > 0 {
		msg += " (" + strings.Join(names, ", ") + ")"
	}
	if len(landed) > 0 {
		msg += fmt.Sprintf("; %d commit(s) landed on %s since branch base", len(landed), parentBranch)
	}
	return msg
}

func readLimitedFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit))
}

type lineRange struct {
	start int // 0-based inclusive
	end   int // 0-based inclusive
}

func extractConflictHunks(data []byte, packetBudget int) (hunks []ConflictHunk, usedBytes int, truncated bool) {
	rawLines := strings.Split(string(data), "\n")
	lines := make([]string, len(rawLines))
	for i, l := range rawLines {
		lines[i] = strings.TrimRight(l, "\r")
	}
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	var ranges []lineRange
	for i := 0; i < len(lines); i++ {
		if !isConflictStart(lines[i]) {
			continue
		}
		endIdx := i
		foundEnd := false
		for j := i + 1; j < len(lines); j++ {
			endIdx = j
			if isConflictEnd(lines[j]) {
				foundEnd = true
				break
			}
			if j-i >= maxConflictHunkLines {
				truncated = true
				break
			}
		}
		rStart := max(0, i-conflictContextLines)
		rEnd := min(len(lines)-1, endIdx+conflictContextLines)
		if len(ranges) > 0 && rStart <= ranges[len(ranges)-1].end+1 {
			ranges[len(ranges)-1].end = max(ranges[len(ranges)-1].end, rEnd)
		} else {
			ranges = append(ranges, lineRange{start: rStart, end: rEnd})
		}
		if foundEnd {
			i = endIdx
		} else {
			i = endIdx
		}
	}

	for _, r := range ranges {
		if packetBudget-usedBytes <= 0 {
			truncated = true
			break
		}
		hunkMaxBytes := min(maxConflictHunkBytes, packetBudget-usedBytes)
		var b strings.Builder
		actualEnd := r.start - 1
		lineCount := 0
		for idx := r.start; idx <= r.end; idx++ {
			if lineCount >= maxConflictHunkLines {
				truncated = true
				break
			}
			line := redactConflictText(lines[idx])
			addLen := len(line)
			if b.Len() > 0 {
				addLen++ // newline
			}
			if b.Len()+addLen > hunkMaxBytes {
				truncated = true
				if b.Len() == 0 && hunkMaxBytes > 0 {
					cut := min(len(line), hunkMaxBytes)
					b.WriteString(line[:cut])
					actualEnd = idx
				}
				break
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(line)
			actualEnd = idx
			lineCount++
		}
		if actualEnd < r.start {
			continue
		}
		content := b.String()
		usedBytes += len(content)
		hunks = append(hunks, ConflictHunk{
			StartLine: r.start + 1,
			EndLine:   actualEnd + 1,
			Content:   content,
		})
	}
	return hunks, usedBytes, truncated
}

func isConflictStart(line string) bool {
	return line == "<<<<<<<" || strings.HasPrefix(line, "<<<<<<< ")
}

func isConflictEnd(line string) bool {
	return line == ">>>>>>>" || strings.HasPrefix(line, ">>>>>>> ")
}

// hasConflictMarkers reports whether a file holds the first or last line of a conflict. The
// ======= between them proves nothing: it also underlines headings.
func hasConflictMarkers(worktreePath, relPath string) (bool, error) {
	path := filepath.Join(worktreePath, filepath.FromSlash(relPath))
	if st, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	} else if !st.Mode().IsRegular() {
		return false, nil // a submodule or a symbolic link
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for start := true; ; {
		chunk, err := r.ReadSlice('\n') // of a line longer than the buffer, a part
		if start {
			line := strings.TrimRight(string(chunk), "\r\n")
			if isConflictStart(line) || isConflictEnd(line) {
				return true, nil
			}
		}
		start = err == nil
		if err == io.EOF {
			return false, nil
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return false, err
		}
	}
}

// markedFiles lists the files among those given that still hold conflict markers.
func markedFiles(worktreePath string, lists ...[]string) ([]string, error) {
	var marked []string
	for _, rel := range slices.Concat(lists...) {
		if slices.Contains(marked, rel) {
			continue
		}
		has, err := hasConflictMarkers(worktreePath, rel)
		if err != nil {
			return nil, err
		}
		if has {
			marked = append(marked, rel)
		}
	}
	return marked, nil
}

func redactConflictText(s string) string {
	for _, pat := range secretPatterns {
		s = pat.re.ReplaceAllString(s, "[redacted]")
	}
	s = extraRedactREs[0].ReplaceAllString(s, "[redacted]")
	s = extraRedactREs[1].ReplaceAllString(s, "$1=[redacted]")
	return s
}
