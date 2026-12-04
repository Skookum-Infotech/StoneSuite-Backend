package salesforce

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/crmstore"
)

// importLead creates a StoneSuite lead for a Lead somebody made in Salesforce after it
// was connected. Older Leads are left alone, so connecting never floods StoneSuite.
// A Lead whose email StoneSuite already knows is not imported: an unlinked StoneSuite
// lead is joined to it by the push that follows, and anyone else is noted once.
func (s *Service) importLead(ctx context.Context, pool *pgxpool.Pool, rec sfRecord) (bool, error) {
	known, unlinkedLead, err := findByEmail(ctx, pool, rec.Fields[fEmail])
	if err != nil {
		return false, err
	}
	if unlinkedLead {
		return false, nil
	}
	if known != "" {
		return false, s.skipImport(ctx, pool, rec, "not imported, "+known+" already has this email in StoneSuite")
	}
	core, err := importFields(ctx, pool, rec)
	if err != nil {
		return false, err
	}
	// Whoever connected Salesforce owns what it brings in.
	var owner string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(connected_by::text, '') FROM sf_connection WHERE id = 1`).Scan(&owner); err != nil {
		return false, fmt.Errorf("salesforce: read who connected: %w", err)
	}
	// The lead and its link are saved together: a lead left without one would be
	// imported again.
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("salesforce: begin import: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	created, err := crmstore.CreateLeadTx(ctx, tx, crmstore.CreateInput{OwnerUserID: owner, CoreFields: core})
	var refused crmstore.ClientError
	if errors.As(err, &refused) {
		_ = tx.Rollback(ctx)
		return false, s.skipImport(ctx, pool, rec, "not imported: "+refused.Msg)
	}
	if err != nil {
		return false, fmt.Errorf("create lead: %w", err)
	}
	r, err := latestStage(ctx, tx, created.ID)
	if err != nil {
		return false, err
	}
	snap := snapshot{Local: textProps(r.propsFor(ObjectLead)), Remote: rec.Fields}
	if err := saveLink(ctx, tx, ObjectLead, r.UUID, link{SFID: rec.ID, Hash: r.contentHash(false), Snap: snap}); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("salesforce: commit import: %w", err)
	}
	s.logQuiet(ctx, pool, LogEntry{ObjectType: ObjectLead, Direction: DirectionPull, LocalID: r.UUID, SFID: rec.ID,
		Status: StatusOK, Message: "Imported " + r.label()})
	s.notifyPulled(pool, typeLead)
	return true, nil
}

// skipImport notes why a Lead was not imported, once: the same Lead comes round again
// each time it is edited.
func (s *Service) skipImport(ctx context.Context, pool *pgxpool.Pool, rec sfRecord, why string) error {
	msg := rec.Fields[fFirstName] + " " + rec.Fields[fLastName] + ": " + why
	var noted bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sf_sync_log
		WHERE object_type = $1 AND sf_id = $2 AND direction = $3 AND status = $4)`,
		ObjectLead, rec.ID, DirectionPull, StatusSkipped).Scan(&noted); err != nil {
		return fmt.Errorf("salesforce: check sync log: %w", err)
	}
	if !noted {
		s.logQuiet(ctx, pool, LogEntry{ObjectType: ObjectLead, Direction: DirectionPull, SFID: rec.ID,
			Status: StatusSkipped, Message: msg})
	}
	return nil
}

// findByEmail looks for a live lead, prospect or customer with this email. known names
// it; unlinkedLead means there is a lead with it that has no Salesforce Lead yet.
func findByEmail(ctx context.Context, pool *pgxpool.Pool, email string) (known string, unlinkedLead bool, err error) {
	if email == "" {
		return "", false, nil
	}
	rec, err := scanRecord(pool.QueryRow(ctx, localSelect+`
		AND lower(btrim(c.customer_contact_email)) = lower($1::text)
		AND NOT EXISTS (SELECT 1 FROM customer k WHERE k.customer_parent_id = c.customer_id AND k.customer_deleted_at IS NULL)
		ORDER BY (rt.record_type_code = 'LEAD' AND NOT EXISTS (SELECT 1 FROM sf_entity_map m WHERE m.local_id = c.customer_uuid::text)) DESC,
			c.customer_id LIMIT 1`, email))
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("salesforce: look for the email: %w", err)
	}
	if rec.TypeCode == typeLead {
		var linked bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sf_entity_map WHERE local_id = $1)`, rec.UUID).Scan(&linked); err != nil {
			return "", false, fmt.Errorf("salesforce: check link: %w", err)
		}
		unlinkedLead = !linked
	}
	return rec.label(), unlinkedLead, nil
}

// importFields maps a Salesforce Lead to a new StoneSuite lead. Over-long values are
// cut here: the link's snapshot remembers both sides, so a cut value is never sent back.
func importFields(ctx context.Context, pool *pgxpool.Pool, rec sfRecord) (map[string]any, error) {
	f := rec.Fields
	line1, line2 := splitStreet(f[fStreet])
	core := map[string]any{
		"customer_name":                    clip(f[fCompany], maxName),
		"customer_authorized_person_fname": clip(f[fFirstName], maxPersonName),
		"customer_authorized_person_lname": clip(f[fLastName], maxPersonName),
		"customer_contact_email":           clip(f[fEmail], maxEmail),
		"customer_primary_phonenum":        clip(f[fPhone], maxPhone),
		"customer_cmpny_website":           clip(f[fWebsite], maxWebsite),
		"customer_addr_line1":              clip(line1, maxLine),
		"customer_addr_line2":              clip(line2, maxLine),
		"customer_addr_city":               clip(f[fCity], maxCity),
		"customer_addr_zip":                clip(f[fZip], maxZip),
	}
	if f[fCompany] == "" {
		core["customer_name"] = clip(localRecord{FirstName: f[fFirstName], LastName: f[fLastName]}.personName(), maxName)
	}
	country := ""
	if f[fCountry] != "" {
		id, name, err := findCountry(ctx, pool, f[fCountry])
		if err != nil {
			return nil, err
		}
		if id > 0 {
			core["customer_addr_country"], country = strconv.Itoa(id), name
		}
	}
	if f[fState] != "" {
		id, _, err := findState(ctx, pool, country, f[fState])
		if err != nil {
			return nil, err
		}
		if id > 0 {
			core["customer_addr_state"] = strconv.Itoa(id)
		}
	}
	return core, nil
}

func clip(s string, limit int) string {
	if r := []rune(s); len(r) > limit {
		return string(r[:limit])
	}
	return s
}
