package salesforce

import (
	"context"
	"fmt"
	"maps"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"
)

// push sends one record. A lead is a Salesforce Lead until that Lead is converted,
// here or by hand there. From then on, and for every prospect and customer, it is an
// Account and a Contact. Only fields StoneSuite changed are sent, so a push never
// undoes an edit made in Salesforce.
func (s *Service) push(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord) (RecordResult, error) {
	account, err := chainLink(ctx, pool, ObjectAccount, r.UUID)
	if err != nil {
		return RecordResult{Stage: r.stageLabel()}, err
	}
	if r.TypeCode == typeLead && account.SFID == "" {
		return s.pushLead(ctx, pool, a, r)
	}
	return s.pushAccountContact(ctx, pool, a, r, account)
}

func (s *Service) pushLead(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord) (RecordResult, error) {
	res := RecordResult{Stage: r.stageLabel()}
	lnk, err := chainLink(ctx, pool, ObjectLead, r.UUID)
	if err != nil {
		return res, err
	}
	if lnk.SFID == "" && r.Email != "" {
		if lnk.SFID, err = unusedLead(ctx, pool, a, r.Email); err != nil {
			return res, err
		}
	}
	lnk, res.Action, err = s.send(ctx, pool, a, sendInput{objectType: ObjectLead, link: lnk, props: r.leadProps(false)})
	if err != nil {
		return res, err
	}
	res.SFID, lnk.Hash = lnk.SFID, r.contentHash(false)
	return res, saveLink(ctx, pool, ObjectLead, r.UUID, lnk)
}

// unusedLead finds an open Salesforce Lead with this email that no StoneSuite record
// is linked to. Two StoneSuite leads that share an email must not share a Lead: each
// would keep overwriting the other.
func unusedLead(ctx context.Context, pool *pgxpool.Pool, a *api, email string) (string, error) {
	id, found, err := a.findBy(ctx, ObjectLead, fEmail, email, "IsConverted = false")
	if err != nil {
		return "", fmt.Errorf("find lead: %w", err)
	}
	if !found {
		return "", nil
	}
	var used bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sf_entity_map WHERE object_type = $1 AND sf_id = $2)`,
		ObjectLead, id).Scan(&used); err != nil {
		return "", fmt.Errorf("salesforce: check lead link: %w", err)
	}
	if used {
		return "", nil
	}
	return id, nil
}

func (s *Service) pushAccountContact(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord, account link) (RecordResult, error) {
	res := RecordResult{Stage: r.stageLabel()}
	converted := false
	if account.SFID == "" {
		var err error
		if converted, err = s.convertLinkedLead(ctx, pool, a, r); err != nil {
			return res, err
		}
		if account, err = chainLink(ctx, pool, ObjectAccount, r.UUID); err != nil {
			return res, err
		}
	}
	contact, err := chainLink(ctx, pool, ObjectContact, r.UUID)
	if err != nil {
		return res, err
	}
	oldAccount := account.SFID
	account, accountAction, err := s.send(ctx, pool, a, sendInput{objectType: ObjectAccount, link: account, props: r.accountProps(false)})
	if err != nil {
		return res, err
	}
	// Saved before the contact is sent, so a failure there does not make a second
	// Account next time.
	if err := saveLink(ctx, pool, ObjectAccount, r.UUID, account); err != nil {
		return res, err
	}
	// The Contact belongs to the Account: said when either of them is new.
	contact, contactAction, err := s.send(ctx, pool, a, sendInput{objectType: ObjectContact, link: contact,
		props: r.contactProps(false), accountID: account.SFID, newAccount: account.SFID != oldAccount})
	if err != nil {
		return res, err
	}
	// The contact link carries the content hash, so it is saved last: a run that failed
	// half way is retried.
	contact.Hash = r.contentHash(false)
	if err := saveLink(ctx, pool, ObjectContact, r.UUID, contact); err != nil {
		return res, err
	}
	res.SFID, res.AccountID = contact.SFID, account.SFID
	switch {
	case converted || accountAction == ActionCreated:
		res.Action = ActionCreated
	case accountAction == ActionUnchanged:
		res.Action = contactAction
	default:
		res.Action = ActionUpdated
	}
	return res, nil
}

// convertLinkedLead turns the Lead behind a new prospect into an Account and Contact
// and links them at once: Salesforce converts a Lead only once, so the result must not
// be lost if a later step fails. A Lead somebody already converted there is followed
// instead. It does nothing when the record has no Lead.
func (s *Service) convertLinkedLead(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord) (bool, error) {
	lnk, err := chainLink(ctx, pool, ObjectLead, r.UUID)
	if err != nil || lnk.SFID == "" {
		return false, err
	}
	lead, ok, err := a.read(ctx, ObjectLead, lnk.SFID)
	if err != nil {
		return false, fmt.Errorf("read lead: %w", err)
	}
	if !ok {
		return false, forgetObject(ctx, pool, ObjectLead, lnk.SFID)
	}
	if lead.Converted {
		_, err := s.adoptConverted(ctx, pool, a, r, lead)
		return false, err
	}
	conv, err := a.convertLead(ctx, lnk.SFID)
	if err != nil {
		return false, fmt.Errorf("convert lead: %w", err)
	}
	if err := saveLink(ctx, pool, ObjectAccount, r.UUID, link{SFID: conv.AccountID}); err != nil {
		return false, err
	}
	return true, saveLink(ctx, pool, ObjectContact, r.UUID, link{SFID: conv.ContactID})
}

type sendInput struct {
	objectType string
	link       link // SFID is "" when there is no object yet
	props      map[string]any
	accountID  string // the Account a Contact belongs to
	newAccount bool   // an existing Contact has to be moved to accountID
}

// send writes what StoneSuite changed onto the linked object, or creates it when there
// is none or Salesforce deleted it. It returns the link to save.
func (s *Service) send(ctx context.Context, pool *pgxpool.Pool, a *api, in sendInput) (link, string, error) {
	withAccount := func(props map[string]any) map[string]any {
		out := maps.Clone(props)
		if in.accountID != "" {
			out["AccountId"] = in.accountID
		}
		return out
	}
	if id := in.link.SFID; id != "" {
		changed := in.link.Snap.changedProps(in.props)
		body := changed
		if in.newAccount {
			body = withAccount(changed)
		}
		next := link{SFID: id, Snap: in.link.Snap.pushed(in.props, changed)}
		if len(body) == 0 {
			return next, ActionUnchanged, nil
		}
		err := a.update(ctx, in.objectType, id, body)
		if err == nil {
			return next, ActionUpdated, nil
		}
		if !statusIs(err, http.StatusNotFound) {
			return in.link, "", fmt.Errorf("update %s: %w", in.objectType, err)
		}
		if err := forgetObject(ctx, pool, in.objectType, id); err != nil {
			return in.link, "", err
		}
	}
	id, err := a.create(ctx, in.objectType, withAccount(in.props))
	if err != nil {
		return in.link, "", fmt.Errorf("create %s: %w", in.objectType, err)
	}
	return link{SFID: id, Snap: snapshot{}.pushed(in.props, in.props)}, ActionCreated, nil
}
