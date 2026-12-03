package hubspot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"

	"github.com/jackc/pgx/v5/pgxpool"
)

// MaxPushPerRun bounds one Sync now, so a first sync of a large CRM answers in
// reasonable time; the rest go on the next run, which reports how many are left.
const MaxPushPerRun = 200

// ErrNothingToSync means the record has no email or name to make a contact from.
var ErrNothingToSync = errors.New("hubspot: record has no email or name to sync")

// Push actions reported for one record.
const (
	ActionCreated = "created"
	ActionUpdated = "updated"
)

// RecordResult is what pushing one record did.
type RecordResult struct {
	Action    string `json:"action"` // created | updated (the contact)
	ContactID string `json:"contactId"`
	CompanyID string `json:"companyId,omitempty"`
	Stage     string `json:"stage"`
	Received  int    `json:"received"` // records changed by HubSpot edits read before the push
}

// SyncResult is what one Sync now did.
type SyncResult struct {
	Created   int `json:"created"`
	Updated   int `json:"updated"`
	Unchanged int `json:"unchanged"`
	Skipped   int `json:"skipped"` // nothing to identify a contact by
	Failed    int `json:"failed"`
	Remaining int `json:"remaining"` // changed records left for the next run
	Received  int `json:"received"`  // records changed by edits made in HubSpot

	// CustomFields is false when the StoneSuite fields could not be created in HubSpot.
	CustomFields bool `json:"customFields"`
}

// prepare resolves the connection and the StoneSuite fields for one run.
func (s *Service) prepare(ctx context.Context, pool *pgxpool.Pool) (*api, bool, error) {
	_, hubID, err := s.accessToken(ctx, pool, false)
	if err != nil {
		return nil, false, err
	}
	a := s.apiFor(pool)
	custom, err := s.ensureCustom(ctx, a, hubID)
	if err != nil {
		return nil, false, fmt.Errorf("hubspot: set up StoneSuite fields: %w", err)
	}
	if !custom {
		s.logQuiet(ctx, pool, LogEntry{ObjectType: objectSetup, Direction: DirectionPush, Status: StatusSkipped, Message: errSchemaScope})
	}
	return a, custom, nil
}

// pullFirst brings in what HubSpot changed before a push overwrites it. A problem
// here is logged and does not stop the push, unless the connection itself is gone.
func (s *Service) pullFirst(ctx context.Context, pool *pgxpool.Pool, a *api, custom bool) (PullResult, error) {
	if err := s.queueModified(ctx, pool, a); err != nil {
		if fatalPull(err) {
			return PullResult{}, err
		}
		slog.WarnContext(ctx, "hubspot: could not look for changed contacts", "err", err)
	}
	res, err := s.drain(ctx, pool, a, custom)
	if err != nil {
		if fatalPull(err) {
			return res, err
		}
		slog.WarnContext(ctx, "hubspot: could not pull changed contacts", "err", err)
	}
	return res, nil
}

// SyncAll pulls contact edits made in HubSpot, then pushes every lead, prospect and
// customer that changed since its last push (at most MaxPushPerRun). One record
// failing does not stop the run: it is counted and written to the log.
func (s *Service) SyncAll(ctx context.Context, pool *pgxpool.Pool) (SyncResult, error) {
	release, err := lockSync(ctx, pool)
	if err != nil {
		return SyncResult{}, err
	}
	defer release()
	a, custom, err := s.prepare(ctx, pool)
	if err != nil {
		return SyncResult{}, err
	}
	res := SyncResult{CustomFields: custom}
	pulled, err := s.pullFirst(ctx, pool, a, custom)
	res.Received, res.Failed = pulled.Received, pulled.Failed
	if err != nil {
		return res, err
	}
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
		case ok && m.Hash == r.contentHash(custom):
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
		out, err := s.pushLogged(ctx, pool, a, r, custom)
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
// prospect pushes the record it was converted into, which is what HubSpot tracks.
// Its contact is read first, so a newer edit made in HubSpot is not overwritten.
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
	a, custom, err := s.prepare(ctx, pool)
	if err != nil {
		return RecordResult{}, err
	}
	received, err := s.pullLinked(ctx, pool, a, rec, custom)
	if err != nil {
		return RecordResult{}, err
	}
	if received > 0 {
		if rec, err = latestStage(ctx, pool, rec.UUID); err != nil {
			return RecordResult{}, err
		}
	}
	out, err := s.pushLogged(ctx, pool, a, rec, custom)
	out.Received = received
	return out, err
}

// pullLinked brings in HubSpot's newer edits to one record's contact, if it has one,
// and returns how many records changed. Unlike pullFirst a failure stops the push:
// without knowing what HubSpot holds, the push could overwrite a newer edit.
func (s *Service) pullLinked(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord, custom bool) (int, error) {
	id, err := chainMapping(ctx, pool, ObjectContact, r.UUID)
	if err != nil || id == "" {
		return 0, err
	}
	res, err := s.pullContact(ctx, pool, a, queuedEvent{HSID: id}, custom)
	if err != nil {
		s.logQuiet(ctx, pool, LogEntry{ObjectType: ObjectContact, Direction: DirectionPull, LocalID: r.UUID, HSID: id,
			Status: StatusError, Message: r.label() + ": " + err.Error()})
		return res.Received, fmt.Errorf("hubspot: read contact before sending: %w", err)
	}
	return res.Received, nil
}

// pushLogged pushes one record and writes the outcome to the sync log.
func (s *Service) pushLogged(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord, custom bool) (RecordResult, error) {
	out, err := s.push(ctx, pool, a, r, custom)
	entry := LogEntry{ObjectType: ObjectContact, Direction: DirectionPush, LocalID: r.UUID, HSID: out.ContactID, Status: StatusOK}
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

// logQuiet writes a log row; a failed write is reported to the server log only,
// never in place of the sync's own outcome.
func (s *Service) logQuiet(ctx context.Context, pool *pgxpool.Pool, e LogEntry) {
	if err := LogSync(ctx, pool, e); err != nil {
		slog.Warn("hubspot sync log write failed", "err", err)
	}
}

// push sends one record: its contact, its company when it names one, and the link
// between them. The contact is the one already linked to this record or to the
// record it was converted from, else the HubSpot contact with the same email,
// else a new one. Companies are found the same way, by domain or else by name.
func (s *Service) push(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord, custom bool) (RecordResult, error) {
	res := RecordResult{Stage: r.stageLabel()}
	contactID, created, err := s.upsert(ctx, pool, a, upsertInput{
		objectType: ObjectContact, uuid: r.UUID, props: r.contactProps(custom),
		lifecycle: r.lifecycle(), matchProp: propEmail,
	})
	if err != nil {
		return res, fmt.Errorf("contact: %w", err)
	}
	res.ContactID, res.Action = contactID, ActionUpdated
	if created {
		res.Action = ActionCreated
	}
	if cp := r.companyProps(custom); cp != nil {
		match := propDomain
		if cp[propDomain] == "" {
			match = propName
		}
		companyID, _, err := s.upsert(ctx, pool, a, upsertInput{
			objectType: ObjectCompany, uuid: r.UUID, props: cp, lifecycle: r.lifecycle(), matchProp: match,
		})
		if err != nil {
			return res, fmt.Errorf("company: %w", err)
		}
		res.CompanyID = companyID
		if err := a.associate(ctx, contactID, companyID); err != nil {
			return res, fmt.Errorf("link contact to company: %w", err)
		}
		if err := saveMapping(ctx, pool, ObjectCompany, r.UUID, companyID, ""); err != nil {
			return res, err
		}
	}
	// The contact link carries the content hash, so it is saved last: a run that
	// failed half way is retried in full next time.
	if err := saveMapping(ctx, pool, ObjectContact, r.UUID, contactID, r.contentHash(custom)); err != nil {
		return res, err
	}
	return res, nil
}

type upsertInput struct {
	objectType string
	uuid       string
	props      map[string]string
	lifecycle  string // target HubSpot lifecycle stage
	matchProp  string // property to look an unlinked object up by
}

// upsert finds the object for one record (linked, else matched by matchProp),
// then updates it or creates it. The lifecycle stage is only ever moved forward.
func (s *Service) upsert(ctx context.Context, pool *pgxpool.Pool, a *api, in upsertInput) (id string, created bool, err error) {
	var current crmObject
	found := false
	if id, err = chainMapping(ctx, pool, in.objectType, in.uuid); err != nil {
		return "", false, err
	}
	if id != "" {
		if current, found, err = a.get(ctx, in.objectType, id, propLifecycle); err != nil {
			return "", false, err
		}
		if !found {
			// Deleted or merged away in HubSpot: forget it and look again.
			if err := forgetObject(ctx, pool, in.objectType, id); err != nil {
				return "", false, err
			}
		}
	}
	if !found {
		if v := in.props[in.matchProp]; v != "" {
			if current, found, err = a.findBy(ctx, in.objectType, in.matchProp, v, propLifecycle); err != nil {
				return "", false, err
			}
		}
	}
	props := make(map[string]string, len(in.props)+1)
	for k, v := range in.props {
		props[k] = v
	}
	if in.lifecycle != "" && lifecycleUpdate(current.Properties[propLifecycle], in.lifecycle) {
		props[propLifecycle] = in.lifecycle
	}
	if !found {
		id, err = a.create(ctx, in.objectType, props)
		if existing := existingID(err); existing != "" {
			// HubSpot's search lags its writes, so a contact made moments ago (an
			// earlier record with the same email in this run) can be missed above;
			// HubSpot then names it in the conflict, and that one is updated instead.
			return existing, false, a.update(ctx, in.objectType, existing, props)
		}
		return id, err == nil, err
	}
	return current.ID, false, a.update(ctx, in.objectType, current.ID, props)
}

// existingIDPattern finds the id in HubSpot's "Contact already exists. Existing ID: 123".
var existingIDPattern = regexp.MustCompile(`Existing ID: ?(\d+)`)

// existingID is the id of the object a 409 create collided with, or "".
func existingID(err error) string {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		return ""
	}
	if m := existingIDPattern.FindStringSubmatch(apiErr.Body); m != nil {
		return m[1]
	}
	return ""
}
