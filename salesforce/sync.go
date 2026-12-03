package salesforce

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"
)

// MaxPushPerRun bounds one Sync now, so a first sync of a large CRM answers in
// reasonable time; the rest go on the next run, which reports how many are left.
const MaxPushPerRun = 200

// ErrNothingToSync means the record has no email or name to make a Lead/Contact from.
var ErrNothingToSync = errors.New("salesforce: record has no email or name to sync")

// Push actions reported for one record.
const (
	ActionCreated = "created"
	ActionUpdated = "updated"
)

// RecordResult is what pushing one record did.
type RecordResult struct {
	Action    string `json:"action"`
	SFID      string `json:"sfId"` // the Lead id (lead stage) or Contact id (prospect/customer)
	AccountID string `json:"accountId,omitempty"`
	Stage     string `json:"stage"`
}

// SyncResult is what one Sync now did.
type SyncResult struct {
	Created   int `json:"created"`
	Updated   int `json:"updated"`
	Unchanged int `json:"unchanged"`
	Skipped   int `json:"skipped"` // nothing to identify a record by
	Failed    int `json:"failed"`
	Remaining int `json:"remaining"` // changed records left for the next run
}

// prepare resolves the connection for one run.
func (s *Service) prepare(ctx context.Context, pool *pgxpool.Pool) (*api, error) {
	if _, _, err := s.accessToken(ctx, pool, false); err != nil {
		return nil, err
	}
	return s.apiFor(pool), nil
}

// SyncAll pushes every lead, prospect and customer that changed since its last
// push (at most MaxPushPerRun). One record failing does not stop the run: it is
// counted and written to the log. Salesforce edits are not pulled yet (step 3).
func (s *Service) SyncAll(ctx context.Context, pool *pgxpool.Pool) (SyncResult, error) {
	release, err := lockSync(ctx, pool)
	if err != nil {
		return SyncResult{}, err
	}
	defer release()
	a, err := s.prepare(ctx, pool)
	if err != nil {
		return SyncResult{}, err
	}
	var res SyncResult
	recs, err := currentRecords(ctx, pool)
	if err != nil {
		return res, err
	}
	links, err := contactMappings(ctx, pool)
	if err != nil {
		return res, err
	}
	var queue []localRecord
	for _, r := range recs {
		switch m, ok := links[r.UUID]; {
		case !r.identifiable():
			res.Skipped++
		case ok && m.Hash == r.contentHash(false):
			res.Unchanged++
		default:
			queue = append(queue, r)
		}
	}
	if len(queue) > MaxPushPerRun {
		res.Remaining = len(queue) - MaxPushPerRun
		queue = queue[:MaxPushPerRun]
	}
	for _, r := range queue {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		out, err := s.pushLogged(ctx, pool, a, r)
		switch {
		case err != nil:
			res.Failed++
		case out.Action == ActionCreated:
			res.Created++
		default:
			res.Updated++
		}
	}
	return res, nil
}

// SyncRecord pushes one record now, whether or not it changed. An old lead or
// prospect pushes the record it was converted into, which is what Salesforce tracks.
func (s *Service) SyncRecord(ctx context.Context, pool *pgxpool.Pool, uuid string) (RecordResult, error) {
	rec, err := latestStage(ctx, pool, uuid)
	if err != nil {
		return RecordResult{}, err
	}
	if !rec.identifiable() {
		return RecordResult{}, ErrNothingToSync
	}
	release, err := lockSync(ctx, pool)
	if err != nil {
		return RecordResult{}, err
	}
	defer release()
	a, err := s.prepare(ctx, pool)
	if err != nil {
		return RecordResult{}, err
	}
	return s.pushLogged(ctx, pool, a, rec)
}

// pushLogged pushes one record and writes the outcome to the sync log.
func (s *Service) pushLogged(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord) (RecordResult, error) {
	out, err := s.push(ctx, pool, a, r)
	objectType := ObjectContact
	if r.TypeCode == typeLead {
		objectType = ObjectLead
	}
	entry := LogEntry{ObjectType: objectType, Direction: DirectionPush, LocalID: r.UUID, SFID: out.SFID, Status: StatusOK}
	if err != nil {
		entry.Status, entry.Message = StatusError, r.label()+": "+err.Error()
	} else {
		verb := "Updated"
		if out.Action == ActionCreated {
			verb = "Created"
		}
		entry.Message = verb + " " + r.label()
	}
	s.logQuiet(ctx, pool, entry)
	return out, err
}

func (s *Service) logQuiet(ctx context.Context, pool *pgxpool.Pool, e LogEntry) {
	if err := LogSync(ctx, pool, e); err != nil {
		slog.Warn("salesforce sync log write failed", "err", err)
	}
}

// push sends one record. A lead stage pushes a Salesforce Lead. A prospect or
// customer pushes an Account and Contact: the chain's existing one if there is
// one, otherwise converting the chain's Lead if there is one, otherwise a fresh
// Account and Contact with no Lead behind them.
func (s *Service) push(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord) (RecordResult, error) {
	if r.TypeCode == typeLead {
		return s.pushLead(ctx, pool, a, r)
	}
	return s.pushAccountContact(ctx, pool, a, r)
}

func (s *Service) pushLead(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord) (RecordResult, error) {
	res := RecordResult{Stage: r.stageLabel()}
	leadID, err := chainMapping(ctx, pool, ObjectLead, r.UUID)
	if err != nil {
		return res, err
	}
	found := leadID != ""
	if !found && r.Email != "" {
		leadID, found, err = a.findBy(ctx, ObjectLead, "Email", r.Email, "IsConverted = false")
		if err != nil {
			return res, fmt.Errorf("find lead: %w", err)
		}
	}
	props := r.leadProps(false)
	if found {
		if err := a.update(ctx, ObjectLead, leadID, props); err != nil {
			if statusIs(err, http.StatusNotFound) {
				// Deleted in Salesforce: forget it and create a fresh one.
				if ferr := forgetObject(ctx, pool, ObjectLead, leadID); ferr != nil {
					return res, ferr
				}
				found = false
			} else {
				return res, fmt.Errorf("update lead: %w", err)
			}
		}
	}
	res.Action = ActionUpdated
	if !found {
		if leadID, err = a.create(ctx, ObjectLead, props); err != nil {
			return res, fmt.Errorf("create lead: %w", err)
		}
		res.Action = ActionCreated
	}
	res.SFID = leadID
	if err := saveMapping(ctx, pool, ObjectLead, r.UUID, leadID, r.contentHash(false)); err != nil {
		return res, err
	}
	return res, nil
}

func (s *Service) pushAccountContact(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord) (RecordResult, error) {
	res := RecordResult{Stage: r.stageLabel()}
	accountID, err := chainMapping(ctx, pool, ObjectAccount, r.UUID)
	if err != nil {
		return res, err
	}
	contactID, err := chainMapping(ctx, pool, ObjectContact, r.UUID)
	if err != nil {
		return res, err
	}
	res.Action = ActionUpdated
	if accountID == "" {
		leadID, err := chainMapping(ctx, pool, ObjectLead, r.UUID)
		if err != nil {
			return res, err
		}
		if leadID != "" {
			conv, err := a.convertLead(ctx, leadID)
			if err != nil {
				return res, fmt.Errorf("convert lead: %w", err)
			}
			accountID, contactID = conv.AccountID, conv.ContactID
		} else {
			if accountID, err = a.create(ctx, ObjectAccount, r.accountProps(false)); err != nil {
				return res, fmt.Errorf("create account: %w", err)
			}
		}
		res.Action = ActionCreated
	}
	if err := a.update(ctx, ObjectAccount, accountID, r.accountProps(false)); err != nil {
		return res, fmt.Errorf("update account: %w", err)
	}
	if contactID == "" {
		props := r.contactProps(false)
		props["AccountId"] = accountID
		if contactID, err = a.create(ctx, ObjectContact, props); err != nil {
			return res, fmt.Errorf("create contact: %w", err)
		}
	} else if err := a.update(ctx, ObjectContact, contactID, r.contactProps(false)); err != nil {
		return res, fmt.Errorf("update contact: %w", err)
	}
	res.SFID, res.AccountID = contactID, accountID
	if err := saveMapping(ctx, pool, ObjectAccount, r.UUID, accountID, ""); err != nil {
		return res, err
	}
	if err := saveMapping(ctx, pool, ObjectContact, r.UUID, contactID, r.contentHash(false)); err != nil {
		return res, err
	}
	return res, nil
}
