package auth

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// ComputersGroup is the one group a minter token may create tokens in.
const ComputersGroup = "computers"

const EnrollmentCodeTTL = 10 * time.Minute

var (
	ErrForbidden = errors.New("token may not do that")
	// ErrSourceTaken is a push token asked for a source that holds a live one in another group.
	ErrSourceTaken = errors.New("source is in another group")
	nameRE         = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
)

func validName(kind, v string) error {
	if !nameRE.MatchString(v) {
		return fmt.Errorf("%s must be 1 to 63 lower-case letters, digits, dots, dashes or underscores", kind)
	}
	return nil
}

// enrollmentCode is short enough to type: 20 base32 characters in groups of five, 100 bits.
func enrollmentCode() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	var b [20]byte
	rand.Read(b[:])
	var out strings.Builder
	for i, c := range b {
		if i > 0 && i%5 == 0 {
			out.WriteByte('-')
		}
		out.WriteByte(alphabet[int(c)%len(alphabet)])
	}
	return out.String()
}

// CreateEnrollmentCode makes a single-use code, valid for 10 minutes, that a hand-built host trades for a
// source token in group.
func (s *Service) CreateEnrollmentCode(actor, group string) (string, error) {
	if err := validName("group", group); err != nil {
		return "", err
	}
	code := s.tag() + enrollmentCode()
	if _, err := s.DB.Exec(`INSERT INTO enrollment_codes (hash, grp, created_by, expires) VALUES (?, ?, ?, ?)`,
		hash(code), group, actor, s.now().Add(EnrollmentCodeTTL).Unix()); err != nil {
		return "", err
	}
	s.Audit(actor, "enrollment code", "group "+group)
	return code, nil
}

type GroupKey struct {
	ID      string `json:"id"`
	Group   string `json:"group"`
	Created int64  `json:"created"`
	Expires int64  `json:"expires"`
	Revoked bool   `json:"revoked"`
	// Scopes and Targets are a read token's: what it may read, and the deployment targets it is kept to.
	Scopes  []string `json:"scopes,omitempty"`
	Targets []string `json:"targets,omitempty"`
}

// CreateGroupKey makes a reusable key that any host of one group trades for its own source token at boot.
func (s *Service) CreateGroupKey(actor, group string, ttl time.Duration) (string, GroupKey, error) {
	if err := validName("group", group); err != nil {
		return "", GroupKey{}, err
	}
	key, h := secret("wtg_" + s.tag())
	now := s.now()
	k := GroupKey{ID: shortID(), Group: group, Created: now.Unix(), Expires: now.Add(ttl).Unix()}
	if _, err := s.DB.Exec(`INSERT INTO group_keys (hash, id, grp, created_by, created, expires) VALUES (?, ?, ?, ?, ?, ?)`,
		h, k.ID, group, actor, k.Created, k.Expires); err != nil {
		return "", GroupKey{}, err
	}
	s.Audit(actor, "group key", k.ID+" for group "+group)
	return key, k, nil
}

func (s *Service) RevokeGroupKey(actor, id string) error {
	res, err := s.DB.Exec(`UPDATE group_keys SET revoked = ? WHERE id = ? AND revoked IS NULL`, s.now().Unix(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	s.Audit(actor, "revoke group key", id)
	return nil
}

func (s *Service) GroupKeys() ([]GroupKey, error) {
	rows, err := s.DB.Query(`SELECT id, grp, created, expires, revoked IS NOT NULL FROM group_keys ORDER BY created DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GroupKey
	for rows.Next() {
		var k GroupKey
		if err := rows.Scan(&k.ID, &k.Group, &k.Created, &k.Expires, &k.Revoked); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Service) newToken(kind, source, group, actor string) (string, string, error) {
	return s.issue(kind, source, group, actor, false)
}

// issue makes a minter or push token. A source keeps its group while it holds a live push token: a push
// token for it in another group is refused with ErrSourceTaken, so only an admin, by revoking its tokens,
// moves it. With replace, the source's other live push tokens are revoked in the same transaction: a host
// enrolling again (rebuilt, or reinstalled without its token file) takes over its name, and whatever held
// the old token stops pushing as it, which its absence alarm shows.
func (s *Service) issue(kind, source, group, actor string, replace bool) (string, string, error) {
	prefix := "wtt_"
	if kind == "minter" {
		prefix = "wtm_"
	}
	token, h := secret(prefix + s.tag())
	id := shortID()
	now := s.now().Unix()
	tx, err := s.DB.Begin()
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	var replaced []string
	if kind == "source" {
		rows, err := tx.Query(`SELECT id, grp FROM machine_tokens WHERE kind = 'source' AND source = ? AND revoked IS NULL AND (expires IS NULL OR expires > ?)`, source, now)
		if err != nil {
			return "", "", err
		}
		for rows.Next() {
			var old, grp string
			if err := rows.Scan(&old, &grp); err != nil {
				rows.Close()
				return "", "", err
			}
			if grp != group {
				rows.Close()
				return "", "", fmt.Errorf("%w: %s is in group %s; an admin revokes its token to move it", ErrSourceTaken, source, grp)
			}
			replaced = append(replaced, old)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return "", "", err
		}
		if replace {
			for _, old := range replaced {
				if _, err := tx.Exec(`UPDATE machine_tokens SET revoked = ? WHERE id = ?`, now, old); err != nil {
					return "", "", err
				}
			}
		}
	}
	if _, err := tx.Exec(`INSERT INTO machine_tokens (hash, id, kind, source, grp, created_by, created) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		h, id, kind, source, group, actor, now); err != nil {
		return "", "", err
	}
	if err := tx.Commit(); err != nil {
		return "", "", err
	}
	detail := fmt.Sprintf("%s %s for %s in group %s", kind, id, source, group)
	if replace && len(replaced) > 0 {
		detail += ", replacing " + strings.Join(replaced, ", ")
	}
	s.Audit(actor, "token", detail)
	return token, id, nil
}

// Enroll trades an enrollment code or a group key for a token that may push for source only.
func (s *Service) Enroll(credential, source string) (string, error) {
	if err := validName("source", source); err != nil {
		return "", err
	}
	now := s.now().Unix()
	var group string
	if strings.HasPrefix(credential, "wtg_") {
		var id string
		err := s.DB.QueryRow(`SELECT id, grp FROM group_keys WHERE hash = ? AND revoked IS NULL AND expires > ?`, hash(credential), now).Scan(&id, &group)
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrInvalid
		} else if err != nil {
			return "", err
		}
		token, _, err := s.issue("source", source, group, "group key "+id, true)
		return token, err
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE enrollment_codes SET used = 1 WHERE hash = ? AND used = 0 AND expires > ?`, hash(strings.ToUpper(credential)), now)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", ErrInvalid
	}
	if err := tx.QueryRow(`SELECT grp FROM enrollment_codes WHERE hash = ?`, hash(strings.ToUpper(credential))).Scan(&group); err != nil {
		return "", err
	}
	// A code for the wrong group stays unused, so the host can enroll under another name.
	var other string
	err = tx.QueryRow(`SELECT grp FROM machine_tokens WHERE kind = 'source' AND source = ? AND grp != ? AND revoked IS NULL AND (expires IS NULL OR expires > ?) LIMIT 1`,
		source, group, now).Scan(&other)
	if err == nil {
		return "", fmt.Errorf("%w: %s is in group %s; an admin revokes its token to move it", ErrSourceTaken, source, other)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	token, _, err := s.issue("source", source, group, "enrollment code", true)
	return token, err
}

// CreateMinterToken makes the token a scheduler holds to mint per-task tokens in the computers group.
func (s *Service) CreateMinterToken(actor, name string) (string, string, error) {
	if err := validName("name", name); err != nil {
		return "", "", err
	}
	return s.newToken("minter", name, ComputersGroup, actor)
}

// MaxMintTTL is the longest a minted push token may live.
const MaxMintTTL = 7 * 24 * time.Hour

// Mint uses a minter token to make a push token for one source in the computers group that expires after
// ttl, for a short-lived machine such as an ECS task. It returns the token and when it expires.
func (s *Service) Mint(minter, source string, ttl time.Duration) (string, time.Time, error) {
	if err := validName("source", source); err != nil {
		return "", time.Time{}, err
	}
	if ttl <= 0 || ttl > MaxMintTTL {
		return "", time.Time{}, fmt.Errorf("ttl must be more than 0 and at most %s", MaxMintTTL)
	}
	t, err := s.lookup(minter)
	if err != nil {
		return "", time.Time{}, err
	}
	if t.Kind != "minter" {
		return "", time.Time{}, ErrForbidden
	}
	token, id, err := s.newToken("source", source, ComputersGroup, "minter "+t.ID)
	if err != nil {
		return "", time.Time{}, err
	}
	expires := s.now().Add(ttl)
	if _, err := s.DB.Exec(`UPDATE machine_tokens SET expires = ? WHERE id = ?`, expires.Unix(), id); err != nil {
		return "", time.Time{}, err
	}
	return token, expires, nil
}

type Token struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Source  string `json:"source"`
	Group   string `json:"group"`
	Created int64  `json:"created"`
	Revoked bool   `json:"revoked"`
	// Scopes, Targets and Groups are a read token's: what it may read, the deployment targets it is kept
	// to, and the groups whose sources it is kept to.
	Scopes  []string `json:"scopes,omitempty"`
	Targets []string `json:"targets,omitempty"`
	Groups  []string `json:"groups,omitempty"`
}

func (s *Service) lookup(token string) (Token, error) {
	var t Token
	err := s.DB.QueryRow(`SELECT id, kind, source, grp, created FROM machine_tokens WHERE hash = ? AND revoked IS NULL AND (expires IS NULL OR expires > ?)`, hash(token), s.now().Unix()).
		Scan(&t.ID, &t.Kind, &t.Source, &t.Group, &t.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return Token{}, ErrInvalid
	}
	return t, err
}

// PushToken returns a live source token, before the push body is read, so an unknown caller never makes
// the collector decompress anything.
func (s *Service) PushToken(token string) (Token, error) {
	t, err := s.lookup(token)
	if err != nil {
		return Token{}, err
	}
	if t.Kind != "source" {
		return Token{}, ErrForbidden
	}
	return t, nil
}

// CheckPush says whether token may push for source. It reads the database on every call, so a revoked
// token is refused from its next request.
func (s *Service) CheckPush(token, source string) (Token, error) {
	t, err := s.lookup(token)
	if err != nil {
		return Token{}, err
	}
	if t.Kind != "source" || t.Source != source {
		return Token{}, ErrForbidden
	}
	return t, nil
}

// RevokeToken revokes a machine, deploy or read token by id.
func (s *Service) RevokeToken(actor, id string) error {
	res, err := s.DB.Exec(`UPDATE machine_tokens SET revoked = ? WHERE id = ? AND revoked IS NULL`, s.now().Unix(), id)
	if err != nil {
		return err
	}
	revoked, _ := res.RowsAffected()
	for _, table := range []string{"deploy_tokens", "read_tokens"} {
		if revoked == 1 {
			break
		}
		if res, err = s.DB.Exec(`UPDATE `+table+` SET revoked = ? WHERE id = ? AND revoked IS NULL`, s.now().Unix(), id); err != nil {
			return err
		}
		revoked, _ = res.RowsAffected()
	}
	if revoked != 1 {
		return ErrNotFound
	}
	s.Audit(actor, "revoke token", id)
	return nil
}

// Tokens lists machine tokens, then deploy tokens (kind "deploy") and read tokens (kind "read"), each
// with its name as Source.
func (s *Service) Tokens() ([]Token, error) {
	// Expired minted tokens are left out: a task's token is spent when the task ends.
	rows, err := s.DB.Query(`SELECT id, kind, source, grp, created, revoked IS NOT NULL FROM machine_tokens WHERE expires IS NULL OR expires > ? ORDER BY created DESC`, s.now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		var t Token
		if err := rows.Scan(&t.ID, &t.Kind, &t.Source, &t.Group, &t.Created, &t.Revoked); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	deploy, err := s.deployTokens()
	if err != nil {
		return nil, err
	}
	read, err := s.readTokens()
	return append(append(out, deploy...), read...), err
}

// SourceGroups maps each source to the group of its newest live token, for grouping the fleet page.
func (s *Service) SourceGroups() (map[string]string, error) {
	rows, err := s.DB.Query(`SELECT source, grp FROM machine_tokens WHERE kind = 'source' AND revoked IS NULL ORDER BY created`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var src, grp string
		if err := rows.Scan(&src, &grp); err != nil {
			return nil, err
		}
		out[src] = grp
	}
	return out, rows.Err()
}

// AppsGroup holds the sources of apps that push through the JSON push API.
const AppsGroup = "apps"

// CreateAppToken makes a source token in the apps group for an app that pushes without the agent.
func (s *Service) CreateAppToken(actor, name string) (string, error) {
	if err := validName("name", name); err != nil {
		return "", err
	}
	token, _, err := s.newToken("source", name, AppsGroup, actor)
	return token, err
}
