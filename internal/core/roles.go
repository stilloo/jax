package core

import (
	"path/filepath"

	"github.com/stilloo/jax/roles"
)

func writeRoleFiles(dir string) error {
	for _, name := range []string{"worker.md", "dispatcher.md"} {
		data, err := roles.Files.ReadFile(name)
		if err != nil {
			return err
		}
		if err := writeIfChanged(filepath.Join(dir, name), data); err != nil {
			return err
		}
	}
	return nil
}
