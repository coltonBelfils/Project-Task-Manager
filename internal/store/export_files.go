package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"ptm/internal/model"
)

// WriteExportDir writes a deterministic, diff-friendly JSONL export to dir:
// project.json plus tasks.jsonl, dependencies.jsonl, references.jsonl, comments.jsonl, notes.jsonl, and stale_rules.jsonl.
func WriteExportDir(dir string, exp model.ProjectExport) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	projBytes, err := json.MarshalIndent(exp.Project, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "project.json"), append(projBytes, '\n'), 0o644); err != nil {
		return err
	}
	if err := writeJSONL(filepath.Join(dir, "tasks.jsonl"), exp.Tasks); err != nil {
		return err
	}
	if err := writeJSONL(filepath.Join(dir, "dependencies.jsonl"), exp.Dependencies); err != nil {
		return err
	}
	if err := writeJSONL(filepath.Join(dir, "references.jsonl"), exp.References); err != nil {
		return err
	}
	if err := writeJSONL(filepath.Join(dir, "comments.jsonl"), exp.Comments); err != nil {
		return err
	}
	if err := writeJSONL(filepath.Join(dir, "notes.jsonl"), exp.Notes); err != nil {
		return err
	}
	return writeJSONL(filepath.Join(dir, "stale_rules.jsonl"), exp.StaleRules)
}

func writeJSONL[T any](path string, items []T) error {
	var buf bytes.Buffer
	for _, it := range items {
		b, err := json.Marshal(it)
		if err != nil {
			return err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

// ReadExportDir reads a project export directory created by WriteExportDir.
func ReadExportDir(dir string) (model.ProjectExport, error) {
	var exp model.ProjectExport
	projBytes, err := os.ReadFile(filepath.Join(dir, "project.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return model.ProjectExport{}, model.NewAppError(model.ErrCodeNotFound, fmt.Sprintf("missing %s", filepath.Join(dir, "project.json")), "Run `ptm export` first or pass --dir.")
		}
		return model.ProjectExport{}, err
	}
	if err := json.Unmarshal(projBytes, &exp.Project); err != nil {
		return model.ProjectExport{}, validationErr(fmt.Sprintf("invalid project.json: %v", err))
	}
	if exp.Tasks, err = readJSONL[model.ExportTask](filepath.Join(dir, "tasks.jsonl")); err != nil {
		return model.ProjectExport{}, err
	}
	if exp.Dependencies, err = readJSONL[model.ExportDependency](filepath.Join(dir, "dependencies.jsonl")); err != nil {
		return model.ProjectExport{}, err
	}
	if exp.References, err = readJSONL[model.ExportReference](filepath.Join(dir, "references.jsonl")); err != nil {
		return model.ProjectExport{}, err
	}
	if exp.Comments, err = readJSONL[model.ExportComment](filepath.Join(dir, "comments.jsonl")); err != nil {
		return model.ProjectExport{}, err
	}
	if exp.Notes, err = readJSONL[model.ExportNote](filepath.Join(dir, "notes.jsonl")); err != nil {
		return model.ProjectExport{}, err
	}
	if exp.StaleRules, err = readJSONL[model.ExportStaleRule](filepath.Join(dir, "stale_rules.jsonl")); err != nil {
		return model.ProjectExport{}, err
	}
	return exp, nil
}

func readJSONL[T any](path string) ([]T, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []T{}, nil
		}
		return nil, err
	}
	out := []T{}
	lineNo := 0
	for line := range bytes.Lines(b) {
		lineNo++
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var item T
		if err := json.Unmarshal(line, &item); err != nil {
			return nil, validationErr(fmt.Sprintf("%s line %d: %v", filepath.Base(path), lineNo, err))
		}
		out = append(out, item)
	}
	return out, nil
}
