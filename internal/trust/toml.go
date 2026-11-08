package trust

import (
	"fmt"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

type textEdit struct {
	Before string `json:"before"`
	After  string `json:"after"`
	Table  bool   `json:"table,omitempty"`
}
type tableLines struct {
	start, end, key int
	prior           any
}

func findTable(data []byte, project string) (tableLines, error) {
	var object map[string]any
	meta, err := toml.Decode(string(data), &object)
	if err != nil {
		return tableLines{}, err
	}
	found := tableLines{start: -1, end: len(data), key: -1}
	if projects, ok := object["projects"].(map[string]any); ok {
		if p, ok := projects[project].(map[string]any); ok {
			found.prior = p["trust_level"]
		}
	}
	offset := 0
	for _, line := range strings.SplitAfter(string(data), "\n") {
		end := offset + len(line)
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			var header map[string]any
			hm, err := toml.Decode(line, &header)
			if err == nil {
				var prefix map[string]any
				_, err = toml.Decode(string(data[:end]), &prefix)
			}
			if err == nil {
				if found.start >= 0 {
					found.end = offset
					break
				}
				for _, key := range hm.Keys() {
					if slices.Equal([]string(key), []string{"projects", project}) {
						found.start = offset
					}
				}
			}
		} else if found.start >= 0 {
			var value map[string]any
			lm, err := toml.Decode(line, &value)
			if err == nil && lm.IsDefined("trust_level") {
				var prefix map[string]any
				if _, err := toml.Decode(string(data[:end]), &prefix); err == nil {
					found.key = offset
				}
			}
		}
		offset = end
	}
	if meta.IsDefined("projects", project) && found.start < 0 {
		return found, fmt.Errorf("project trust requires an explicit TOML table")
	}
	if found.prior != nil && found.key < 0 {
		return found, fmt.Errorf("trust_level must occupy one TOML line")
	}
	return found, nil
}
func lineEnd(data []byte, start int) int {
	if at := strings.IndexByte(string(data[start:]), '\n'); at >= 0 {
		return start + at + 1
	}
	return len(data)
}
func ensureTOML(data []byte, project string) ([]byte, *textEdit, any, error) {
	t, err := findTable(data, project)
	if err != nil {
		return nil, nil, nil, err
	}
	edit := &textEdit{}
	at := t.key
	end := at
	if t.start < 0 {
		prefix := "\n"
		if len(data) > 0 && data[len(data)-1] != '\n' {
			prefix = "\n\n"
		}
		edit.After = prefix + "[" + toml.Key{"projects", project}.String() + "]\ntrust_level = \"trusted\"\n"
		edit.Table = true
		at, end = len(data), len(data)
	} else if t.key < 0 {
		at = lineEnd(data, t.start)
		end = at
		edit.After = "trust_level = \"trusted\"\n"
		if at > 0 && data[at-1] != '\n' {
			edit.After = "\n" + edit.After
		}
	} else {
		end = lineEnd(data, at)
		edit.Before = string(data[at:end])
		edit.After = "trust_level = \"trusted\""
		if strings.HasSuffix(edit.Before, "\r\n") {
			edit.After += "\r\n"
		} else if strings.HasSuffix(edit.Before, "\n") {
			edit.After += "\n"
		}
		if t.prior == "trusted" {
			edit.After = edit.Before
		}
	}
	result := []byte(string(data[:at]) + edit.After + string(data[end:]))
	var valid map[string]any
	if _, err := toml.Decode(string(result), &valid); err != nil {
		return nil, nil, nil, err
	}
	return result, edit, t.prior, nil
}
func restoreTOML(data []byte, project string, e *entry) ([]byte, error) {
	t, err := findTable(data, project)
	if err != nil {
		return data, err
	}
	if t.prior == e.Prior {
		return data, nil
	}
	if e.Text == nil {
		return data, fmt.Errorf("missing TOML trust recovery text")
	}
	edit := e.Text
	if edit.Table {
		at := strings.LastIndex(string(data), edit.After)
		end := at + len(edit.After)
		prefix := len(edit.After) - len(strings.TrimLeft(edit.After, "\r\n"))
		if at < 0 || at+prefix != t.start || end > t.end || strings.TrimSpace(string(data[end:t.end])) != "" {
			return data, fmt.Errorf("TOML trust table changed while held")
		}
		return []byte(string(data[:at]) + string(data[at+len(edit.After):])), nil
	}
	at := t.key
	if at < 0 {
		if e.Prior == nil {
			return data, nil
		}
		return data, fmt.Errorf("TOML trust key disappeared")
	}
	// An inserted line may own the newline that separated an unterminated header.
	if strings.HasPrefix(edit.After, "\n") {
		at--
	}
	end := at + len(edit.After)
	if at < 0 || end > len(data) || string(data[at:end]) != edit.After {
		return data, fmt.Errorf("TOML trust line changed while held")
	}
	return []byte(string(data[:at]) + edit.Before + string(data[end:])), nil
}
