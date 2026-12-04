package salesforce

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/workflow"
)

// ErrRecordNotFound means the StoneSuite record does not exist, was deleted, or is
// not a lead, prospect or customer.
var ErrRecordNotFound = errors.New("salesforce: record not found")

// localSelect reads lead/prospect/customer rows in localRecord field order. A record
// with a state but no country is in that state's country: Salesforce may refuse a
// state on its own.
const localSelect = `
	SELECT c.customer_uuid::text, rt.record_type_code, COALESCE(cs.crm_status_name, ''),
		COALESCE(c.customer_doc_num, ''), COALESCE(c.customer_name, ''),
		COALESCE(c.customer_authorized_person_fname, ''), COALESCE(c.customer_authorized_person_lname, ''),
		COALESCE(c.customer_contact_email, ''), COALESCE(c.customer_primary_phonenum, ''),
		COALESCE(c.customer_cmpny_website, ''), COALESCE(c.customer_addr_line1, ''),
		btrim(COALESCE(c.customer_addr_line2, '') || ' ' || COALESCE(c.customer_addr_suitenum, '')),
		COALESCE(c.customer_addr_city, ''),
		COALESCE(st.state_name, ''), COALESCE(c.customer_addr_zip, ''),
		COALESCE((SELECT country_name FROM lkp_country
			WHERE country_id = COALESCE(c.customer_addr_country, st.state_country_id)), '')
	FROM customer c
	LEFT JOIN lkp_state st ON st.state_id = c.customer_addr_state
	JOIN lkp_record_type rt ON rt.record_type_id = c.record_type AND rt.record_type_code IN ('LEAD', 'PROS', 'CUST')
	LEFT JOIN lkp_crm_status cs ON cs.crm_status_id = c.customer_crm_status
	WHERE c.customer_deleted_at IS NULL`

func scanRecord(row pgx.Row) (localRecord, error) {
	var r localRecord
	err := row.Scan(&r.UUID, &r.TypeCode, &r.StatusName, &r.Number, &r.Name, &r.FirstName, &r.LastName,
		&r.Email, &r.Phone, &r.Website, &r.Line1, &r.Line2, &r.City, &r.State, &r.Zip, &r.Country)
	return r, err
}

// currentRecords lists every live lead, prospect and customer that has not been
// converted onward: the newest stage of each person, which is what Salesforce shows.
func currentRecords(ctx context.Context, pool *pgxpool.Pool) ([]localRecord, error) {
	rows, err := pool.Query(ctx, localSelect+`
		AND NOT EXISTS (SELECT 1 FROM customer k WHERE k.customer_parent_id = c.customer_id AND k.customer_deleted_at IS NULL)
		ORDER BY c.customer_id`)
	if err != nil {
		return nil, fmt.Errorf("salesforce: list records: %w", err)
	}
	defer rows.Close()
	var out []localRecord
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("salesforce: scan record: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// latestStage returns the newest live record converted from uuid (uuid itself when
// it was never converted), so syncing an old lead pushes the customer it became
// rather than dragging Salesforce back to "Lead".
func latestStage(ctx context.Context, q workflow.Querier, uuid string) (localRecord, error) {
	var tip string
	err := q.QueryRow(ctx, `
		WITH RECURSIVE down AS (
			SELECT customer_id, customer_uuid, 0 AS depth
			FROM customer WHERE customer_uuid = $1::uuid AND customer_deleted_at IS NULL
			UNION ALL
			SELECT k.customer_id, k.customer_uuid, down.depth + 1
			FROM customer k JOIN down ON k.customer_parent_id = down.customer_id
			WHERE k.customer_deleted_at IS NULL AND down.depth < $2
		)
		SELECT customer_uuid::text FROM down ORDER BY depth DESC LIMIT 1`, uuid, maxChainDepth).Scan(&tip)
	if errors.Is(err, pgx.ErrNoRows) {
		return localRecord{}, ErrRecordNotFound
	}
	if err != nil {
		return localRecord{}, fmt.Errorf("salesforce: resolve record: %w", err)
	}
	r, err := scanRecord(q.QueryRow(ctx, localSelect+` AND c.customer_uuid = $1::uuid`, tip))
	if errors.Is(err, pgx.ErrNoRows) {
		return localRecord{}, ErrRecordNotFound
	}
	if err != nil {
		return localRecord{}, fmt.Errorf("salesforce: load record: %w", err)
	}
	return r, nil
}
