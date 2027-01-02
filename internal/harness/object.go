package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// EncodeJSON is json.Marshal without its escaping of &, < and >, which are common in commands.
func EncodeJSON(v any) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSpace(b.Bytes())
}

// Object is a JSON object kept as an ordered list, so that a user's settings file keeps its
// order.
type Object []field

type field struct {
	key string
	val json.RawMessage
}

// ParseObject reads a JSON object; no text is an empty one.
func ParseObject(raw json.RawMessage) (Object, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	var out Object
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = out.Set(t.(string), v)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return out, nil
}

// Encode writes the object on one line.
func (o Object) Encode() json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(EncodeJSON(f.key))
		b.WriteByte(':')
		b.Write(f.val)
	}
	b.WriteByte('}')
	return b.Bytes()
}

// Get returns the value of key, or nil.
func (o Object) Get(key string) json.RawMessage {
	for _, f := range o {
		if f.key == key {
			return f.val
		}
	}
	return nil
}

// Set sets key, in place if it is there; a nil val removes it.
func (o Object) Set(key string, val json.RawMessage) Object {
	for i, f := range o {
		if f.key == key {
			if val == nil {
				return append(o[:i:i], o[i+1:]...)
			}
			o[i].val = val
			return o
		}
	}
	if val == nil {
		return o
	}
	return append(o, field{key, val})
}

// linkTarget follows path while it is a symbolic link (into a dotfiles folder, say) to the file
// to write, which need not exist yet.
func linkTarget(path string) (string, error) {
	for range 40 {
		to, err := os.Readlink(path)
		if err != nil {
			return path, nil // not a link, or nothing there
		}
		if !filepath.IsAbs(to) {
			// The folder may itself be a link, which ".." must start from.
			dir, err := filepath.EvalSymlinks(filepath.Dir(path))
			if err != nil {
				return "", err
			}
			to = filepath.Join(dir, to)
		}
		path = to
	}
	return "", fmt.Errorf("too many symbolic links at %s", path)
}

// EditJSON rewrites a JSON settings file, through a symbolic link if it is one. The first
// time, it keeps the original next to path.
func EditJSON(path string, edit func(Object) (Object, error)) error {
	return EditJSONMode(path, 0o644, edit)
}

// EditJSONMode is EditJSON with an explicit mode for newly created files. When createMode is
// 0600 (files holding secrets such as MCP Bearer tokens), existing files and backups are also
// tightened to 0600 and missing parent directories are created with 0700.
func EditJSONMode(path string, createMode os.FileMode, edit func(Object) (Object, error)) error {
	secret := createMode == 0o600
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	top, err := ParseObject(old)
	if err != nil {
		return err
	}
	if top, err = edit(top); err != nil {
		return err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, top.Encode(), "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	target, err := linkTarget(path)
	if err != nil {
		return err
	}
	mode := createMode
	existed := false
	if st, err := os.Stat(path); err == nil {
		existed = true
		if secret {
			mode = 0o600
		} else {
			mode = st.Mode().Perm()
		}
	}
	if bytes.Equal(out.Bytes(), old) {
		if existed && secret {
			_ = os.Chmod(target, 0o600)
		}
		return nil
	}
	if existed {
		if backup := path + ".before-ptm-link"; !exists(backup) {
			if err := os.WriteFile(backup, old, mode); err != nil {
				return err
			}
			if secret {
				_ = os.Chmod(backup, 0o600)
			}
		}
	}
	dirMode := os.FileMode(0o755)
	if secret {
		dirMode = 0o700
	}
	if err := os.MkdirAll(filepath.Dir(target), dirMode); err != nil {
		return err
	}
	tmp := target + ".ptm-link-tmp"
	if err := os.WriteFile(tmp, out.Bytes(), mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, target)
}
