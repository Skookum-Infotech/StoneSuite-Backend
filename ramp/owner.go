package ramp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// userActive is the Ramp status of a person who may own a vendor.
const userActive = "USER_ACTIVE"

var (
	// ErrUsersNotAllowed means the connection may not read Ramp's users: it was made
	// before users:read was asked for, or the Ramp app does not have that scope.
	ErrUsersNotAllowed = errors.New("ramp: the connection may not read users")
	// ErrUnknownOwner means the chosen person is not an active user of the Ramp business.
	ErrUnknownOwner = errors.New("ramp: not an active Ramp user")
)

// Person is a Ramp user who can own a vendor.
type Person struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// VendorOwners lists the active users of the connected Ramp business, by name.
func (s *Service) VendorOwners(ctx context.Context, pool *pgxpool.Pool) ([]Person, error) {
	a := &api{s: s, pool: pool}
	users, err := a.users(ctx)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden {
		return nil, ErrUsersNotAllowed
	}
	if err != nil {
		return nil, err
	}
	out := []Person{}
	for _, u := range users {
		if u.Status != userActive {
			continue
		}
		name := strings.TrimSpace(u.FirstName + " " + u.LastName)
		if name == "" {
			name = u.Email
		}
		out = append(out, Person{ID: u.ID, Name: name, Email: u.Email})
	}
	slices.SortFunc(out, func(a, b Person) int {
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out, nil
}

// SetVendorOwner chooses who owns the vendors StoneSuite adds to Ramp from now on;
// an empty id chooses nobody.
func (s *Service) SetVendorOwner(ctx context.Context, pool *pgxpool.Pool, id string) error {
	var name string
	if id != "" {
		people, err := s.VendorOwners(ctx, pool)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(people, func(p Person) bool { return p.ID == id })
		if i < 0 {
			return ErrUnknownOwner
		}
		name = people[i].Name
	}
	tag, err := pool.Exec(ctx, `UPDATE ramp_business SET vendor_owner_id = $1, vendor_owner_name = $2
		WHERE id = 1 AND EXISTS (SELECT 1 FROM ramp_connection WHERE id = 1)`, id, name)
	if err != nil {
		return fmt.Errorf("ramp: set vendor owner: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotConnected
	}
	return nil
}

// vendorOwnerID is the chosen owner's Ramp id, "" when nobody is chosen.
func vendorOwnerID(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var id string
	err := pool.QueryRow(ctx, `SELECT vendor_owner_id FROM ramp_business WHERE id = 1`).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("ramp: read vendor owner: %w", err)
	}
	return id, nil
}
