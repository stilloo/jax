package core

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/stilloo/jax/roles"
)

var roleNames = []string{"worker", "dispatcher", "architect", "reviewer"}

// roleFileState compares a store copy with its .shipped record, the
// embedded text and the text shipped before records existed. A nil copy or
// record is missing. Without a record, a copy matching either shipped text
// counts as unedited.
func roleFileState(copy, record, embedded, previous []byte) (edited, behind bool) {
	if record != nil {
		edited = !bytes.Equal(copy, record)
	} else {
		edited = !bytes.Equal(copy, embedded) && (previous == nil || !bytes.Equal(copy, previous))
	}
	return edited, !bytes.Equal(copy, embedded)
}

type roleTexts struct{ copy, record, embedded, previous []byte }

func readRoleTexts(dir, role string) (roleTexts, error) {
	var texts roleTexts
	var err error
	if texts.embedded, err = roles.Files.ReadFile(role + ".md"); err != nil {
		return texts, err
	}
	if texts.previous, err = roles.Files.ReadFile("previous/" + role + ".md"); errors.Is(err, fs.ErrNotExist) {
		texts.previous = nil
	} else if err != nil {
		return texts, err
	}
	read := func(path string) ([]byte, error) {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return data, err
	}
	if texts.copy, err = read(filepath.Join(dir, role+".md")); err != nil {
		return texts, err
	}
	texts.record, err = read(filepath.Join(dir, ".shipped", role+".md"))
	return texts, err
}

// writeRoleFiles brings the store's role copies up to the shipped text
// unless the user edited them; a user's edit is never overwritten.
func writeRoleFiles(dir string) error {
	if err := os.MkdirAll(filepath.Join(dir, ".shipped"), 0700); err != nil {
		return err
	}
	for _, role := range roleNames {
		texts, err := readRoleTexts(dir, role)
		if err != nil {
			return err
		}
		record := filepath.Join(dir, ".shipped", role+".md")
		if texts.copy == nil {
			if err := writeAtomic(filepath.Join(dir, role+".md"), texts.embedded); err != nil {
				return err
			}
			if err := writeAtomic(record, texts.embedded); err != nil {
				return err
			}
			continue
		}
		edited, behind := roleFileState(texts.copy, texts.record, texts.embedded, texts.previous)
		switch {
		case edited:
		case behind:
			if err := writeAtomic(filepath.Join(dir, role+".md"), texts.embedded); err != nil {
				return err
			}
			if err := writeAtomic(record, texts.embedded); err != nil {
				return err
			}
		case texts.record == nil:
			if err := writeAtomic(record, texts.embedded); err != nil {
				return err
			}
		}
	}
	return nil
}

// editedRoles lists the roles whose store copy is edited and behind the
// shipped text.
func editedRoles(dir string) ([]string, error) {
	var stale []string
	for _, role := range roleNames {
		texts, err := readRoleTexts(dir, role)
		if err != nil {
			return nil, err
		}
		if texts.copy == nil {
			continue
		}
		if edited, behind := roleFileState(texts.copy, texts.record, texts.embedded, texts.previous); edited && behind {
			stale = append(stale, role)
		}
	}
	return stale, nil
}

func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}
