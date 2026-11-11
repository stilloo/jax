package core

import "path/filepath"

// ArchitectHomes maps every configured agent whose applied role is
// architect to its agent home, the directory that identifies it.
func (f Factory) ArchitectHomes(q SpecReader) (map[string]string, error) {
	homes := make(map[string]string)
	for _, a := range f.Config.Agents {
		a, err := appliedConfig(q, a)
		if err != nil {
			return nil, err
		}
		if a.Role == "architect" {
			homes[a.Name] = filepath.Join(f.Store.Home, "homes", f.Store.Key, a.Name)
		}
	}
	return homes, nil
}
