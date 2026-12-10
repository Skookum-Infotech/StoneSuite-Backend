package quickbooks

import (
	"encoding/json"
	"fmt"
)

// syncTokenStale marks a customer link whose QuickBooks side changed but was
// not brought in: the StoneSuite customer was Draft, or the customer sync rule
// did not let QuickBooks change it. A real SyncToken is never empty, so the
// marker cannot clash with one. The cursor has moved past that edit, so the next
// run that may take it fetches the customer again by id (catchUp).
const syncTokenStale = ""

// draftWaitReason is logged when a QuickBooks edit reaches a Draft customer.
const draftWaitReason = "QuickBooks changed it, but it is a Draft customer here. Make it Active and the change comes in on the next sync"

// ruleRefusedReason is logged when the customer sync rule keeps a QuickBooks edit out.
const ruleRefusedReason = "QuickBooks changed it, but the sync rule does not let QuickBooks change customers. Set the Customers rule to QuickBooks or Automatic and the change comes in on the next sync"

// waitForActive handles a QuickBooks customer whose StoneSuite counterpart is
// Draft. Draft customers stay out of the sync, but a QuickBooks edit must not
// vanish. An unlinked Draft, or one QuickBooks did not change, needs nothing.
func (c *customerSync) waitForActive(l localCustomer, q *qboCustomer, m Mapping) {
	if m.QBOID == "" || c.noPull {
		return
	}
	if fieldsFromQBO(*q, c.g).Hash() == m.ContentHash {
		return
	}
	c.markStale(l, q, m, draftWaitReason)
}

// markStale logs why a QuickBooks edit was not brought in and marks the link so
// it is fetched again once it can be. Already marked: logged then, not again.
func (c *customerSync) markStale(l localCustomer, q *qboCustomer, m Mapping, why string) {
	if m.QBOID != "" && m.SyncToken == syncTokenStale {
		return
	}
	stale := Mapping{EntityType: EntityCustomer, LocalID: l.UUID, QBOID: q.ID, SyncToken: syncTokenStale, ContentHash: m.ContentHash}
	if err := UpsertMapping(c.ctx, c.pool, stale); err != nil {
		c.fail(DirectionPull, l.UUID, q.ID, l.Fields.Name, err)
		return
	}
	c.maps.set(stale)
	c.skip(DirectionPull, l.UUID, q.ID, l.Fields.Name, why)
}

// catchUp reconciles a customer whose QuickBooks edit was held back (Draft, or
// refused by the sync rule): the edit was before the cursor, so it is fetched by id.
func (c *customerSync) catchUp(l localCustomer, m Mapping) {
	q, err := c.fetchByID(m.QBOID)
	if err != nil {
		c.fail(DirectionPull, l.UUID, m.QBOID, l.Fields.Name, err)
		return
	}
	if q == nil {
		c.skip(DirectionPull, l.UUID, m.QBOID, l.Fields.Name, "QuickBooks no longer has the customer it is linked to")
		return
	}
	c.done[l.UUID] = true
	c.reconcile(l, q, m, false)
}

// fetchByID reads one QuickBooks customer, active or not; nil when there is none.
func (c *customerSync) fetchByID(id string) (*qboCustomer, error) {
	rows, err := c.svc.Query(c.ctx, c.pool, "Customer",
		"select * from Customer where Active in (true, false) and Id = "+qboQuote(id))
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	var q qboCustomer
	if err := json.Unmarshal(rows[0], &q); err != nil {
		return nil, fmt.Errorf("quickbooks: decode customer: %w", err)
	}
	return &q, nil
}
