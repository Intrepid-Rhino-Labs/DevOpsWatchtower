package auth

// GroupSetting is what an admin has said about a group of sources. OnDemand marks hosts that start and
// stop as work needs them, such as a pool of test runners: the dashboard expects them to come and go.
type GroupSetting struct {
	Name     string `json:"name"`
	OnDemand bool   `json:"on_demand"`
}

// GroupSettings returns the settings of every group that has any.
func (s *Service) GroupSettings() (map[string]GroupSetting, error) {
	rows, err := s.DB.Query(`SELECT name, on_demand FROM group_settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]GroupSetting{}
	for rows.Next() {
		var g GroupSetting
		if err := rows.Scan(&g.Name, &g.OnDemand); err != nil {
			return nil, err
		}
		out[g.Name] = g
	}
	return out, rows.Err()
}

// SetOnDemand marks a group's hosts as on demand, or not, and records who did it.
func (s *Service) SetOnDemand(actor, group string, on bool) error {
	if err := validName("group", group); err != nil {
		return err
	}
	_, err := s.DB.Exec(`INSERT INTO group_settings (name, on_demand, updated_by, updated) VALUES (?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET on_demand = excluded.on_demand, updated_by = excluded.updated_by, updated = excluded.updated`,
		group, on, actor, s.now().Unix())
	if err != nil {
		return err
	}
	state := "always on"
	if on {
		state = "on demand"
	}
	s.Audit(actor, "group setting", "group "+group+" "+state)
	return nil
}
