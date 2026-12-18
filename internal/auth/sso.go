package auth

import (
	"database/sql"
	"errors"
	"strings"
)

// ErrLinkTaken refuses linking a provider identity that another person has linked already.
var ErrLinkTaken = errors.New("that sign-in is linked to another person here")

// SSOLink is a person's link to an OpenID Connect provider.
type SSOLink struct {
	Issuer  string `json:"issuer"`
	Email   string `json:"email"`
	Created int64  `json:"created"`
}

// LinkSSO links person to the provider identity (issuer, subject), replacing the person's earlier link to
// that issuer. It refuses an identity another person has linked.
func (s *Service) LinkSSO(p *Person, issuer, subject, email string) error {
	tx, err := s.pdb().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owner int64
	err = tx.QueryRow(`SELECT person_id FROM sso_links WHERE issuer = ? AND subject = ?`, issuer, subject).Scan(&owner)
	switch {
	case err == nil && owner != p.ID:
		return ErrLinkTaken
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	}
	if _, err := tx.Exec(`DELETE FROM sso_links WHERE person_id = ? AND issuer = ?`, p.ID, issuer); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO sso_links (issuer, subject, person_id, email, created) VALUES (?, ?, ?, ?, ?)`,
		issuer, subject, p.ID, strings.ToLower(email), s.now().Unix()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Audit(p.Email, "sign-in linked", issuer+" as "+email)
	return nil
}

// UnlinkSSO removes the person's link to issuer.
func (s *Service) UnlinkSSO(p *Person, issuer string) error {
	res, err := s.pdb().Exec(`DELETE FROM sso_links WHERE person_id = ? AND issuer = ?`, p.ID, issuer)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	s.Audit(p.Email, "sign-in unlinked", issuer)
	return nil
}

// SSOLinkOf returns the person's link to issuer, or ErrNotFound.
func (s *Service) SSOLinkOf(p *Person, issuer string) (SSOLink, error) {
	l := SSOLink{Issuer: issuer}
	err := s.pdb().QueryRow(`SELECT email, created FROM sso_links WHERE person_id = ? AND issuer = ?`, p.ID, issuer).Scan(&l.Email, &l.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return SSOLink{}, ErrNotFound
	}
	return l, err
}

// PersonBySSO finds the person who linked (issuer, subject), working in their last organization, and notes
// the use. ErrNotFound when nobody has.
func (s *Service) PersonBySSO(issuer, subject string) (*Person, error) {
	var id int64
	err := s.pdb().QueryRow(`SELECT person_id FROM sso_links WHERE issuer = ? AND subject = ?`, issuer, subject).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	s.pdb().Exec(`UPDATE sso_links SET last_used = ? WHERE issuer = ? AND subject = ?`, s.now().Unix(), issuer, subject)
	return s.PersonByID(id)
}
