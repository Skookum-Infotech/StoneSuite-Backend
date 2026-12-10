package quickbooks

import (
	"errors"
	"strings"
)

func equalFold(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// parentOf resolves a QuickBooks parent id to the local customer it is linked to.
func (c *customerSync) parentOf(qboParentID string) (uuid string, id int, err error) {
	if qboParentID == "" {
		return "", 0, nil
	}
	pm, ok := c.maps.byQBO[qboParentID]
	if !ok {
		return "", 0, errParentUnsynced
	}
	p, ok := c.locals[pm.LocalID]
	if !ok {
		return "", 0, errParentUnsynced
	}
	return p.UUID, p.ID, nil
}

// pull writes QuickBooks' version of a customer onto the linked StoneSuite one
// and reports whether it succeeded.
func (c *customerSync) pull(l localCustomer, q *qboCustomer, qf CustomerFields) bool {
	parentUUID, parentID, err := c.parentOf(qf.ParentQBOID)
	if errors.Is(err, errParentUnsynced) {
		c.skip(DirectionPull, l.UUID, q.ID, l.Fields.Name, "QuickBooks says its parent customer is not linked here yet")
		return false
	}
	if err := applyPulled(c.ctx, c.pool, c.g, l, qf, parentUUID, parentID); err != nil {
		if errors.Is(err, errNameTaken) {
			c.skip(DirectionPull, l.UUID, q.ID, l.Fields.Name, "QuickBooks renamed it to a name another StoneSuite customer already has")
			return false
		}
		c.fail(DirectionPull, l.UUID, q.ID, l.Fields.Name, err)
		return false
	}
	// Remember what StoneSuite now holds, not what QuickBooks sent: anything it
	// could not take (a blank email, an over-long value) must not read as a change
	// on the next run.
	fresh, ff, err := c.reread(l.UUID)
	if err == nil {
		err = c.remember(l.UUID, q, ff.Hash())
	}
	if err != nil {
		c.fail(DirectionPull, l.UUID, q.ID, l.Fields.Name, err)
		return false
	}
	c.res.Received++
	c.record(DirectionPull, l.UUID, q.ID, StatusOK, "Received "+fresh.Fields.Name)
	return true
}

// importOne creates a StoneSuite customer for a QuickBooks one that has no
// counterpart and makes it Active, so its invoices, payments, credit memos and
// later QuickBooks edits come in too: it is a real customer of the company's
// books. Active grants no portal access (that stays a separate staff action). When
// customer approvers are configured the customer stays Draft until approved, and
// the log says so. QuickBooks customers that cannot be created (inactive, no
// email, parent unknown, name taken) are skipped with the reason logged.
func (c *customerSync) importOne(q *qboCustomer) {
	if c.noPull {
		return // the customer sync rule says QuickBooks does not add customers here
	}
	qf := fieldsFromQBO(*q, c.g)
	switch {
	case !qf.Active:
		return // an inactive customer nobody has here is not worth bringing over
	case qf.Name == "":
		return
	case qf.Email == "":
		c.skip(DirectionPull, "", q.ID, qf.Name, "StoneSuite needs a contact email and this QuickBooks customer has none")
		return
	}
	_, parentID, err := c.parentOf(qf.ParentQBOID)
	if err != nil {
		c.skip(DirectionPull, "", q.ID, qf.Name, "its parent customer is not linked here yet")
		return
	}
	uuid, err := createImported(c.ctx, c.pool, c.g, c.actor, qf, parentID)
	if err != nil {
		// A customer with this name already exists (e.g. an Inactive one): not a failure.
		c.skip(DirectionPull, "", q.ID, qf.Name, err.Error())
		return
	}
	l, lf, err := c.reread(uuid)
	if err == nil {
		err = c.remember(uuid, q, lf.Hash())
	}
	if err != nil {
		c.fail(DirectionPull, uuid, q.ID, qf.Name, err)
		return
	}
	c.done[uuid] = true
	// Linked first, so a customer that cannot be made Active is still the
	// QuickBooks one's counterpart, not a stray duplicate on the next run.
	draftWhy, err := activateImported(c.ctx, c.pool, uuid, c.actor)
	if err != nil {
		c.fail(DirectionPull, uuid, q.ID, qf.Name, err)
		return
	}
	c.res.Imported++
	if draftWhy != "" {
		c.record(DirectionPull, uuid, q.ID, StatusOK, "Imported "+l.Fields.Name+" as a Draft customer: "+draftWhy)
		return
	}
	c.record(DirectionPull, uuid, q.ID, StatusOK, "Imported "+l.Fields.Name)
}
