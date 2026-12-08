package ramp

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/duplicate"
	"stonesuite-backend/vendors"
)

// ErrNoVendorEmail means Ramp cannot be given this vendor: it requires a contact email.
var ErrNoVendorEmail = errors.New("ramp: vendor has no email")

const maxVendorName = 150 // vendor_legal_name

// ensureVendor returns the Ramp id of a StoneSuite vendor, finding the vendor in Ramp
// (by our id, then by name) or creating it there. action says which it was:
// ActionCreated, ActionUpdated (Ramp had it without its state) or ActionLinked.
func (a *api) ensureVendor(ctx context.Context, uuid string) (id, action string, err error) {
	v, err := vendors.Get(ctx, a.pool, uuid)
	if errors.Is(err, vendors.ErrNotFound) {
		return "", "", ErrRecordNotFound
	}
	if err != nil {
		return "", "", fmt.Errorf("ramp: load vendor: %w", err)
	}
	state, err := vendorState(ctx, a.pool, uuid)
	if err != nil {
		return "", "", err
	}
	linked, err := vendorLink(ctx, a.pool, "local_id", "ramp_id", uuid)
	if err != nil {
		return "", "", err
	}
	if linked != "" {
		rv, err := a.vendor(ctx, linked)
		if err == nil {
			return linked, a.fillState(ctx, uuid, linked, rv.State, state), nil
		}
		if !notFound(err) {
			return "", "", err
		}
	}
	found, err := a.findVendor(ctx, uuid, v.DisplayName)
	if err != nil {
		return "", "", err
	}
	if found.ID != "" {
		action = a.fillState(ctx, uuid, found.ID, found.State, state)
		return found.ID, action, saveVendorLink(ctx, a.pool, uuid, found.ID)
	}
	email := strings.TrimSpace(v.Email)
	if email == "" && v.ContactPoint != nil {
		email = strings.TrimSpace(v.ContactPoint.Email)
	}
	if email == "" {
		return "", "", fmt.Errorf("%w: add an email to vendor %s", ErrNoVendorEmail, v.DisplayName)
	}
	owner, err := vendorOwnerID(ctx, a.pool)
	if err != nil {
		return "", "", err
	}
	if id, err = a.createVendor(ctx, vendorCreate{Name: v.DisplayName, ExternalID: uuid,
		Contact: vendorContact{Email: email}, State: state, OwnerID: owner}); err != nil {
		return "", "", err
	}
	return id, ActionCreated, saveVendorLink(ctx, a.pool, uuid, id)
}

// fillState gives a vendor Ramp already has its state, when Ramp has none. A state
// set in Ramp is left alone. Ramp refusing it is reported, not allowed to hold up
// the vendor's bills.
func (a *api) fillState(ctx context.Context, uuid, rampID, theirs, ours string) (action string) {
	if theirs != "" || ours == "" {
		return ActionLinked
	}
	if err := a.updateVendor(ctx, rampID, vendorPatch{State: ours}); err != nil {
		logQuiet(ctx, a.pool, LogEntry{ObjectType: ObjectVendor, Direction: DirectionPush, LocalID: uuid,
			RampID: rampID, Status: StatusError, Message: "Could not set the vendor's state in Ramp: " + plain(err)})
		return ActionLinked
	}
	return ActionUpdated
}

// findVendor looks for an active Ramp vendor that is this one; its ID is "" when
// there is none.
func (a *api) findVendor(ctx context.Context, uuid, name string) (rampVendor, error) {
	byID, err := a.vendors(ctx, url.Values{"external_vendor_id": {uuid}})
	if err != nil {
		return rampVendor{}, err
	}
	for _, v := range byID {
		if v.ExternalID == uuid && v.IsActive {
			return v, nil
		}
	}
	byName, err := a.vendors(ctx, url.Values{"name": {name}})
	if err != nil {
		return rampVendor{}, err
	}
	for _, v := range byName {
		if v.IsActive && duplicate.Key(v.Name) == duplicate.Key(name) {
			return v, nil
		}
	}
	return rampVendor{}, nil
}

// localVendor returns the StoneSuite vendor for a Ramp bill's vendor: the linked one,
// the one Ramp holds our id for, the one with that name, or a new organization.
func (a *api) localVendor(ctx context.Context, rampID, name string, actor int) (string, error) {
	local, err := vendorLink(ctx, a.pool, "ramp_id", "local_id", rampID)
	if err != nil {
		return "", err
	}
	if local != "" {
		_, err := vendors.Get(ctx, a.pool, local)
		if err == nil {
			return local, nil
		}
		if !errors.Is(err, vendors.ErrNotFound) {
			return "", fmt.Errorf("ramp: load linked vendor: %w", err)
		}
	}
	rv, err := a.vendor(ctx, rampID)
	if err != nil {
		return "", err
	}
	if rv.Name != "" {
		name = rv.Name
	}
	local, err = matchVendor(ctx, a.pool, rv.ExternalID, name)
	if err != nil {
		return "", err
	}
	if local == "" {
		if local, err = createLocalVendor(ctx, a.pool, name, rv.State, actor); err != nil {
			return "", err
		}
		logQuiet(ctx, a.pool, LogEntry{ObjectType: ObjectVendor, Direction: DirectionPull, LocalID: local,
			RampID: rampID, Status: StatusOK, Message: "Created vendor " + name})
	}
	return local, saveVendorLink(ctx, a.pool, local, rampID)
}

// matchVendor finds the live vendor with this id or name, "" when there is none.
func matchVendor(ctx context.Context, pool *pgxpool.Pool, externalID, name string) (string, error) {
	const localName = `CASE WHEN v.vendor_type = 'Person'
		THEN concat_ws(' ', NULLIF(btrim(v.vendor_given_name), ''), NULLIF(btrim(v.vendor_family_name), ''))
		ELSE v.vendor_legal_name END`
	var id string
	err := pool.QueryRow(ctx, `
		SELECT v.vendor_uuid::text FROM vendor v
		WHERE v.vendor_deleted_at IS NULL AND (v.vendor_uuid::text = $1 OR `+
		duplicate.NormalizeSQL(localName)+` = `+duplicate.NormalizeSQL("$2::text")+`)
		ORDER BY v.vendor_uuid::text = $1 DESC, v.vendor_id LIMIT 1`, externalID, name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("ramp: match vendor: %w", err)
	}
	return id, nil
}

func createLocalVendor(ctx context.Context, pool *pgxpool.Pool, name, state string, actor int) (string, error) {
	var in vendors.CreateVendorInput
	in.VendorType = "Organization"
	in.LegalName = clip(strings.TrimSpace(name), maxVendorName)
	if state != "" {
		id, err := stateID(ctx, pool, state)
		if err != nil {
			return "", err
		}
		in.StateID = id
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("ramp: begin vendor: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	id, err := vendors.CreateTx(ctx, tx, in, actor)
	if err != nil {
		return "", fmt.Errorf("create vendor %s: %w", name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("ramp: commit vendor: %w", err)
	}
	return id, nil
}
