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
	skillsBlock           []byte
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
	if d.toml {
		d.data, d.skillsBlock, err = splitSkillsBlock(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
	}
	return d, nil
}
func (d *document) bytes() ([]byte, error) {
	if d.toml {
		return append(append([]byte(nil), d.data...), d.skillsBlock...), nil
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

// editJSON walks the two parents of a projects/<path>/<leaf> setting.
func (d *document) editJSON(p string, value any, entries map[string]*entry, prune []string) (*entry, error) {
	parts := keys(p)
	prefixes := []string{"/projects", p[:strings.LastIndex(p, "/")]}
	parents := []map[string]any{d.object}
	var created []string
	for i, key := range parts[:2] {
		child, exists := parents[i][key]
		nested, ok := child.(map[string]any)
		if exists && !ok {
			return nil, fmt.Errorf("trust config %s must be an object", key)
		}
		owned := !exists
		for _, e := range entries {
			owned = owned || slices.Contains(e.Created, prefixes[i])
		}
		if owned {
			created = append(created, prefixes[i])
		}
		if !exists {
			nested = map[string]any{}
			parents[i][key] = nested
		}
		parents = append(parents, nested)
	}
	leaf := parents[2]
	prior := leaf[parts[2]]
	if value == nil {
		delete(leaf, parts[2])
	} else {
		leaf[parts[2]] = value
	}
	for i := 1; i >= 0; i-- {
		if slices.Contains(prune, prefixes[i]) && len(parents[i+1]) == 0 {
			delete(parents[i], parts[i])
		}
	}
	return &entry{Prior: prior, Created: created}, nil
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
	edit, err := d.editJSON(pointer(project, "hasTrustDialogAccepted"), true, entries, nil)
	if err != nil {
		return nil, err
	}
	if e == nil {
		e = edit
	}
	return e, nil
}
func (d *document) restore(p string, e *entry) error {
	if d.toml {
		data, err := restoreTOML(d.data, keys(p)[1], e)
		d.data = data
		return err
	}
	_, err := d.editJSON(p, e.Prior, nil, e.Created)
	return err
}
