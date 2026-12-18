package status

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// An organization's handle is its address on a collector that gives each its own (acme in
// acme.watch.example.com); it is kept in status_slugs, unique across the collector.

// HandleOf is an organization's handle, "" when it has none.
func HandleOf(people *sql.DB, org int64) string {
	var h string
	people.QueryRow(`SELECT slug FROM status_slugs WHERE org_id = ?`, org).Scan(&h)
	return h
}

// CheckHandle says why a handle cannot be taken, or nil.
func CheckHandle(h string) error {
	switch {
	case !slugRE.MatchString(h):
		return fmt.Errorf("%w: an address is 3 to 40 lower-case letters, digits and dashes", ErrInvalid)
	case slices.Contains(Reserved, h):
		return fmt.Errorf("%w: %q is kept for the service itself; choose another address", ErrInvalid, h)
	}
	return nil
}

// SetHandle gives an organization a handle, freeing its old one.
func SetHandle(people *sql.DB, org int64, h string) error {
	h = strings.ToLower(strings.TrimSpace(h))
	if err := CheckHandle(h); err != nil {
		return err
	}
	tx, err := people.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owner int64
	err = tx.QueryRow(`SELECT org_id FROM status_slugs WHERE slug = ?`, h).Scan(&owner)
	if err == nil && owner != org {
		return ErrSlugTaken
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM status_slugs WHERE org_id = ?`, org); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO status_slugs (slug, org_id) VALUES (?, ?)`, h, org); err != nil {
		return err
	}
	return tx.Commit()
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// EnsureHandle gives an organization without a handle one made from its name, numbered if taken.
func EnsureHandle(people *sql.DB, org int64, name string) (string, error) {
	if h := HandleOf(people, org); h != "" {
		return h, nil
	}
	base := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(base) > 32 {
		base = strings.Trim(base[:32], "-")
	}
	if len(base) < 3 || slices.Contains(Reserved, base) {
		base = "org-" + base
		base = strings.Trim(base, "-")
		if len(base) < 3 {
			base = fmt.Sprintf("org-%d", org)
		}
	}
	for i := 1; i < 1000; i++ {
		h := base
		if i > 1 {
			h = fmt.Sprintf("%s-%d", base, i)
		}
		if err := SetHandle(people, org, h); err == nil {
			return h, nil
		} else if !errors.Is(err, ErrSlugTaken) {
			return "", err
		}
	}
	return "", fmt.Errorf("no free address for organization %d", org)
}
