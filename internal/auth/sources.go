package auth

import "errors"

// MustStay returns the sources an admin has marked as must stay up: hosts that should never stop. Such a
// source is never retired, by its own goodbye or by EC2 saying its instance is terminated, and its going
// missing is an alarm (alarm.MustStayRule).
func (s *Service) MustStay() (map[string]bool, error) {
	rows, err := s.DB.Query(`SELECT source FROM source_settings WHERE must_stay = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var src string
		if err := rows.Scan(&src); err != nil {
			return nil, err
		}
		out[src] = true
	}
	return out, rows.Err()
}

// SetMustStay marks a source as must stay up, or not, and records who did it.
func (s *Service) SetMustStay(actor, source string, on bool) error {
	if source == "" || len(source) > 255 {
		return errors.New("source must be 1 to 255 characters")
	}
	_, err := s.DB.Exec(`INSERT INTO source_settings (source, must_stay, updated_by, updated) VALUES (?, ?, ?, ?)
		ON CONFLICT (source) DO UPDATE SET must_stay = excluded.must_stay, updated_by = excluded.updated_by, updated = excluded.updated`,
		source, on, actor, s.now().Unix())
	if err != nil {
		return err
	}
	state := "may stop"
	if on {
		state = "must stay up"
	}
	s.Audit(actor, "source setting", source+" "+state)
	return nil
}
