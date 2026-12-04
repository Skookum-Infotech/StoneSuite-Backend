package salesforce

import (
	"context"
	"errors"
	"log/slog"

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
	// ActionUnchanged means Salesforce already held everything StoneSuite would send.
	ActionUnchanged = "unchanged"
)

// RecordResult is what pushing one record did.
type RecordResult struct {
	Action    string `json:"action"`
	SFID      string `json:"sfId"` // the Lead id (lead stage) or Contact id (prospect/customer)
	AccountID string `json:"accountId,omitempty"`
	Stage     string `json:"stage"`
	Received  bool   `json:"received"` // a Salesforce edit was brought in before the push
	// LeftOut names the address parts the org does not list ("Country", "State").
	LeftOut []string `json:"leftOut,omitempty"`
}

// SyncResult is what one Sync now did.
type SyncResult struct {
	Created   int `json:"created"`
	Updated   int `json:"updated"`
	Unchanged int `json:"unchanged"`
	Skipped   int `json:"skipped"` // nothing to identify a record by
	Failed    int `json:"failed"`
	Remaining int `json:"remaining"` // changed records left for the next run
	Received  int `json:"received"`  // records changed by edits made in Salesforce
	Imported  int `json:"imported"`  // leads created from new Salesforce Leads
}

// prepare resolves the connection for one run.
func (s *Service) prepare(ctx context.Context, pool *pgxpool.Pool) (*api, error) {
	if _, _, err := s.accessToken(ctx, pool, false); err != nil {
		return nil, err
	}
	return s.apiFor(pool), nil
}

// SyncAll brings in edits and new Leads made in Salesforce, then pushes every lead,
// prospect and customer that changed since its last push (at most MaxPushPerRun). One
// record failing does not stop the run: it is counted and written to the log.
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
	pulled, err := s.pullFirst(ctx, pool, a)
	res := SyncResult{Received: pulled.Received, Imported: pulled.Imported, Failed: pulled.Failed}
	if err != nil {
		return res, err
	}
	recs, err := currentRecords(ctx, pool)
	if err != nil {
		return res, err
	}
	hashes, err := pushedHashes(ctx, pool)
	if err != nil {
		return res, err
	}
	var queue []localRecord
	for _, r := range recs {
		switch hash, ok := hashes[r.UUID]; {
		case !r.identifiable():
			res.Skipped++
		case ok && hash == r.contentHash(false):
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
		case out.Action == ActionUnchanged:
			res.Unchanged++
		default:
			res.Updated++
		}
	}
	return res, nil
}

// SyncRecord pushes one record now, whether or not it changed. An old lead or
// prospect pushes the record it was converted into, which is what Salesforce tracks.
// Salesforce's side is read first, so a newer edit made there is not overwritten.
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
	received, err := s.pullLinked(ctx, pool, a, rec)
	if err != nil {
		s.logQuiet(ctx, pool, LogEntry{ObjectType: logObject(rec), Direction: DirectionPull, LocalID: rec.UUID,
			Status: StatusError, Message: rec.label() + ": " + err.Error()})
		return RecordResult{}, err
	}
	if received {
		if rec, err = latestStage(ctx, pool, rec.UUID); err != nil {
			return RecordResult{}, err
		}
	}
	out, err := s.pushLogged(ctx, pool, a, rec)
	out.Received = received
	return out, err
}

// logObject is the kind of Salesforce object a record is logged under.
func logObject(r localRecord) string {
	if r.TypeCode == typeLead {
		return ObjectLead
	}
	return ObjectContact
}

// pushLogged pushes one record and writes the outcome to the sync log. A push that had
// nothing to send is not an event.
func (s *Service) pushLogged(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord) (RecordResult, error) {
	out, err := s.push(ctx, pool, a, r)
	if err == nil && out.Action == ActionUnchanged {
		return out, nil
	}
	objectType := logObject(r)
	if out.AccountID != "" {
		objectType = ObjectContact // a lead whose Lead was converted in Salesforce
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
		if len(out.LeftOut) > 0 {
			entry.Message += ", without its " + fieldLabelList(out.LeftOut) + ": not in this Salesforce org's address lists"
		}
	}
	s.logQuiet(ctx, pool, entry)
	return out, err
}

func (s *Service) logQuiet(ctx context.Context, pool *pgxpool.Pool, e LogEntry) {
	if err := LogSync(ctx, pool, e); err != nil {
		slog.Warn("salesforce sync log write failed", "err", err)
	}
}
