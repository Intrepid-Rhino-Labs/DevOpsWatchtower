package status

import (
	"fmt"
	"strings"
)

// NameKey is the key a thing in the fleet has its display name under: a source by its own name, a check
// as probe:<name>, a group as group:<name>.
func NameKey(kind, ref string) string {
	switch kind {
	case KindCheck:
		return "probe:" + ref
	case KindGroup:
		return "group:" + ref
	}
	return ref
}

// Names maps each named thing's key to its display name.
func (s *Service) Names() (map[string]string, error) {
	rows, err := s.DB.Query(`SELECT key, name FROM display_names`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, n string
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

// SetName gives a thing in the fleet a display name, or takes it away when name is empty. Components that
// follow the thing take the new name.
func (s *Service) SetName(actor, key, name string) error {
	name = strings.TrimSpace(name)
	switch {
	case key == "" || len(key) > 300:
		return fmt.Errorf("%w: no such thing", ErrInvalid)
	case len(name) > 80:
		return fmt.Errorf("%w: a name is at most 80 characters", ErrInvalid)
	}
	var err error
	if name == "" {
		_, err = s.DB.Exec(`DELETE FROM display_names WHERE key = ?`, key)
	} else {
		_, err = s.DB.Exec(`INSERT INTO display_names (key, name, updated, updated_by) VALUES (?, ?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET name = excluded.name, updated = excluded.updated, updated_by = excluded.updated_by`, key, name, s.now().Unix(), actor)
	}
	if err != nil {
		return err
	}
	// The page's components that follow it carry its name.
	for _, c := range s.fleet() {
		if NameKey(c.Kind, c.Ref) == key {
			display := name
			if display == "" {
				display = ownName(c.Ref)
			}
			_, err = s.DB.Exec(`UPDATE status_components SET name = ? WHERE kind = ? AND ref = ?`, display, componentKind(c.Kind), c.Ref)
			return err
		}
	}
	return nil
}

// SortComponents orders the page's components by name.
func (s *Service) SortComponents() error {
	comps, err := s.Components()
	if err != nil {
		return err
	}
	slicesSortByName(comps)
	for i, c := range comps {
		if _, err := s.DB.Exec(`UPDATE status_components SET position = ? WHERE id = ?`, i+1, c.ID); err != nil {
			return err
		}
	}
	return nil
}
