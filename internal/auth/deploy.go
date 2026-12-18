package auth

import (
	"database/sql"
	"errors"
)

// DeployToken is held by a deploy tool. It may open, extend and finish deployment windows and read them,
// and nothing else: it lives in a table of its own, so no push path ever finds it.
type DeployToken struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Created int64  `json:"created"`
	Revoked bool   `json:"revoked"`
}

// CreateDeployToken makes a deploy token, prefixed wtd_, and returns it once with its id.
func (s *Service) CreateDeployToken(actor, name string) (string, string, error) {
	if err := validName("name", name); err != nil {
		return "", "", err
	}
	token, h := secret("wtd_" + s.tag())
	id := shortID()
	if _, err := s.DB.Exec(`INSERT INTO deploy_tokens (id, hash, name, created_by, created) VALUES (?, ?, ?, ?, ?)`,
		id, h, name, actor, s.now().Unix()); err != nil {
		return "", "", err
	}
	s.Audit(actor, "deploy token", id+" "+name)
	return token, id, nil
}

// CheckDeployToken returns the live deploy token token is, or ErrInvalid.
func (s *Service) CheckDeployToken(token string) (DeployToken, error) {
	var t DeployToken
	err := s.DB.QueryRow(`SELECT id, name, created FROM deploy_tokens WHERE hash = ? AND revoked IS NULL`, hash(token)).Scan(&t.ID, &t.Name, &t.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return DeployToken{}, ErrInvalid
	}
	return t, err
}

func (s *Service) deployTokens() ([]Token, error) {
	rows, err := s.DB.Query(`SELECT id, name, created, revoked IS NOT NULL FROM deploy_tokens ORDER BY created DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		t := Token{Kind: "deploy"}
		if err := rows.Scan(&t.ID, &t.Source, &t.Created, &t.Revoked); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
