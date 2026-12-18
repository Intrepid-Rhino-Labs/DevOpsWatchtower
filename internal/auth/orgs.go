package auth

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Org is an organization: everything a group of people watches, kept apart from every other's.
type Org struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Role    Role   `json:"role,omitempty"`
	Members int    `json:"members,omitempty"`
	Created int64  `json:"created"`
}

// OrgName is an organization's name.
func (s *Service) OrgName(id int64) (string, error) {
	var name string
	err := s.pdb().QueryRow(`SELECT name FROM orgs WHERE id = ?`, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return name, err
}

// OrgsOf lists the organizations a person belongs to, with their role in each.
func (s *Service) OrgsOf(personID int64) ([]Org, error) {
	rows, err := s.pdb().Query(`SELECT o.id, o.name, m.role, o.created FROM members m JOIN orgs o ON o.id = m.org_id WHERE m.person_id = ? ORDER BY o.name, o.id`, personID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Org{}
	for rows.Next() {
		var o Org
		if err := rows.Scan(&o.ID, &o.Name, &o.Role, &o.Created); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// AllOrgs lists every organization, for the collector to start each one's work.
func (s *Service) AllOrgs() ([]Org, error) {
	rows, err := s.pdb().Query(`SELECT o.id, o.name, o.created, (SELECT count(*) FROM members m WHERE m.org_id = o.id) FROM orgs o ORDER BY o.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Org
	for rows.Next() {
		var o Org
		if err := rows.Scan(&o.ID, &o.Name, &o.Created, &o.Members); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func orgName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 80 {
		return "", ErrOrgName
	}
	return name, nil
}

// CreateOrg makes an organization with the person as its admin.
func (s *Service) CreateOrg(p *Person, name string) (int64, error) {
	name, err := orgName(name)
	if err != nil {
		return 0, err
	}
	tx, err := s.pdb().Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := s.now().Unix()
	res, err := tx.Exec(`INSERT INTO orgs (name, created, created_by) VALUES (?, ?, ?)`, name, now, p.Email)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`INSERT INTO members (org_id, person_id, role, notify_alarms, created) VALUES (?, ?, 'admin', 1, ?)`, id, p.ID, now); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// RenameOrg renames this service's organization.
func (s *Service) RenameOrg(actor, name string) error {
	name, err := orgName(name)
	if err != nil {
		return err
	}
	if _, err := s.pdb().Exec(`UPDATE orgs SET name = ? WHERE id = ?`, name, s.OrgID()); err != nil {
		return err
	}
	s.Audit(actor, "rename organization", name)
	return nil
}

// DeleteOrgRecord removes an organization, its memberships and the sessions working in it. The
// organization's own database and series are removed by whoever holds them. The home one stays.
func (s *Service) DeleteOrgRecord(id int64) error {
	if id == 1 {
		return errors.New("the home organization cannot be deleted")
	}
	tx, err := s.pdb().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM sessions WHERE org_id = ?`, `DELETE FROM email_links WHERE org_id = ?`, `DELETE FROM members WHERE org_id = ?`,
		`UPDATE people SET last_org = 1 WHERE last_org = ?`, `DELETE FROM orgs WHERE id = ?`} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO deleted_orgs (id, deleted) VALUES (?, ?)`, id, s.now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// DeletedOrgs lists deleted organizations whose series are still to be removed.
func (s *Service) DeletedOrgs() ([]int64, error) {
	rows, err := s.pdb().Query(`SELECT id FROM deleted_orgs ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// SeriesRemoved records that a deleted organization's series are gone.
func (s *Service) SeriesRemoved(id int64) error {
	_, err := s.pdb().Exec(`DELETE FROM deleted_orgs WHERE id = ?`, id)
	return err
}

// SetRole changes a member's role, keeping at least one admin.
func (s *Service) SetRole(actor, email string, role Role) error {
	if role != Admin && role != Viewer {
		return ErrRole
	}
	return s.changeMember(actor, email, func(tx *sql.Tx, id int64) error {
		_, err := tx.Exec(`UPDATE members SET role = ? WHERE org_id = ? AND person_id = ?`, role, s.OrgID(), id)
		return err
	}, "role", fmt.Sprintf("%s to %s", email, role))
}

// RemoveMember takes a person out of the organization, ending their sessions in it; at least one admin stays.
func (s *Service) RemoveMember(actor, email string) error {
	return s.changeMember(actor, email, func(tx *sql.Tx, id int64) error {
		if _, err := tx.Exec(`DELETE FROM members WHERE org_id = ? AND person_id = ?`, s.OrgID(), id); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM sessions WHERE org_id = ? AND person_id = ?`, s.OrgID(), id)
		return err
	}, "remove member", email)
}

// ErrLastAdmin refuses a change that would leave an organization without an admin.
var ErrLastAdmin = errors.New("an organization needs at least one admin")

func (s *Service) changeMember(actor, email string, change func(*sql.Tx, int64) error, action, detail string) error {
	email, err := normalEmail(email)
	if err != nil {
		return err
	}
	tx, err := s.pdb().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRow(`SELECT p.id FROM people p JOIN members m ON m.person_id = p.id WHERE p.email = ? AND m.org_id = ?`, email, s.OrgID()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if err := change(tx, id); err != nil {
		return err
	}
	var admins int
	if err := tx.QueryRow(`SELECT count(*) FROM members WHERE org_id = ? AND role = 'admin'`, s.OrgID()).Scan(&admins); err != nil {
		return err
	}
	if admins == 0 {
		return ErrLastAdmin
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Audit(actor, action, detail)
	return nil
}
