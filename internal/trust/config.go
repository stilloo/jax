package trust

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

func decodeJSON(data []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("trailing JSON data")
	}
	return nil
}

type document struct {
	data                  []byte
	object                map[string]any
	toml, indent, newline bool
}

func readDocument(file string) (*document, error) {
	data, err := os.ReadFile(file)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	d := &document{data: data, object: map[string]any{}, toml: filepath.Ext(file) == ".toml", indent: bytes.Contains(bytes.TrimSpace(data), []byte("\n")), newline: bytes.HasSuffix(data, []byte("\n"))}
	if err == nil {
		if d.toml {
			_, err = toml.Decode(string(data), &d.object)
		} else {
			err = decodeJSON(data, &d.object)
		}
	}
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if d.object == nil {
		return nil, fmt.Errorf("config must be an object: %s", file)
	}
	return d, nil
}
func (d *document) bytes() ([]byte, error) {
	if d.toml {
		return d.data, nil
	}
	var data []byte
	var err error
	if d.indent {
		data, err = json.MarshalIndent(d.object, "", "  ")
	} else {
		data, err = json.Marshal(d.object)
	}
	if d.newline {
		data = append(data, '\n')
	}
	return data, err
}
func pointer(project, leaf string) string {
	return "/projects/" + strings.ReplaceAll(strings.ReplaceAll(project, "~", "~0"), "/", "~1") + "/" + leaf
}
func keys(pointer string) []string {
	parts := strings.Split(strings.TrimPrefix(pointer, "/"), "/")
	for i, p := range parts {
		parts[i] = strings.ReplaceAll(strings.ReplaceAll(p, "~1", "/"), "~0", "~")
	}
	return parts
}
func alter(m map[string]any, parts []string, value any) (any, error) {
	key := parts[0]
	if len(parts) == 1 {
		prior := m[key]
		if value == nil {
			delete(m, key)
		} else {
			m[key] = value
		}
		return prior, nil
	}
	child, exists := m[key]
	nested, ok := child.(map[string]any)
	if exists && !ok {
		return nil, fmt.Errorf("trust config %s must be an object", key)
	}
	if !exists {
		nested = map[string]any{}
	}
	prior, err := alter(nested, parts[1:], value)
	if err == nil {
		m[key] = nested
	}
	return prior, err
}
func createdParents(m map[string]any, pointer string, entries map[string]*entry) []string {
	var created []string
	parts := strings.Split(strings.TrimPrefix(pointer, "/"), "/")
	prefix := ""
	for _, encoded := range parts[:len(parts)-1] {
		prefix += "/" + encoded
		key := keys(prefix)
		node := m
		exists := true
		for _, part := range key {
			next, ok := node[part].(map[string]any)
			if !ok {
				exists = false
				break
			}
			node = next
		}
		owned := !exists
		for _, e := range entries {
			owned = owned || slices.Contains(e.Created, prefix)
		}
		if owned {
			created = append(created, prefix)
		}
	}
	return created
}
func (d *document) ensure(project string, e *entry, entries map[string]*entry) (*entry, error) {
	if d.toml {
		data, edit, prior, err := ensureTOML(d.data, project)
		if err != nil {
			return nil, err
		}
		d.data = data
		if e == nil {
			e = &entry{Prior: prior, Text: edit}
		}
		return e, nil
	}
	p := pointer(project, "hasTrustDialogAccepted")
	created := createdParents(d.object, p, entries)
	prior, err := alter(d.object, keys(p), true)
	if err != nil {
		return nil, err
	}
	if e == nil {
		e = &entry{Prior: prior, Created: created}
	}
	return e, nil
}
func (d *document) restore(p string, e *entry) error {
	if d.toml {
		data, err := restoreTOML(d.data, keys(p)[1], e)
		d.data = data
		return err
	}
	if _, err := alter(d.object, keys(p), e.Prior); err != nil {
		return err
	}
	for i := len(e.Created) - 1; i >= 0; i-- {
		parts := keys(e.Created[i])
		m := d.object
		for _, k := range parts[:len(parts)-1] {
			next, ok := m[k].(map[string]any)
			if !ok {
				m = nil
				break
			}
			m = next
		}
		if m != nil {
			last := parts[len(parts)-1]
			if node, ok := m[last].(map[string]any); ok && len(node) == 0 {
				delete(m, last)
			}
		}
	}
	return nil
}
