package quickbooks

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrRecordNotFound means the record to sync does not exist (or was deleted).
var ErrRecordNotFound = errors.New("quickbooks: record not found")

// ErrNotSyncableRecord means the entity type is not one the sync covers.
var ErrNotSyncableRecord = errors.New("quickbooks: that record type is not synced")

// recordRef names one StoneSuite record.
type recordRef struct {
	Entity string
	ID     string
}

// SyncRecord brings one StoneSuite record and its QuickBooks counterpart in step,
// using the same rules as a full run: the newest edit wins, a record that is not
// sendable yet (a draft, an unmatched account) is skipped with its reason logged.
//
// The records it points at go first, but only the ones QuickBooks does not have yet:
// an invoice needs its customer and every item on it linked before it can be sent.
// Records that are already linked are left as they are — fixing a linked customer is
// that customer's own sync.
//
// It does not look at anything else QuickBooks changed, and it leaves the pull
// cursors alone, so the next full run still covers everything.
func (s *Service) SyncRecord(ctx context.Context, pool *pgxpool.Pool, entityType, localID, actorIdentityID string) (SyncResult, error) {
	if !IsRecordEntity(entityType) {
		return SyncResult{}, fmt.Errorf("%w: %q", ErrNotSyncableRecord, entityType)
	}
	st, err := s.Status(ctx, pool)
	if err != nil {
		return SyncResult{}, err
	}
	if !st.Connected {
		return SyncResult{}, ErrNotConnected
	}
	return s.syncRecordWithDeps(ctx, pool, recordRef{entityType, localID}, actorIdentityID, map[recordRef]bool{})
}

// syncRecordWithDeps links what ref needs, then syncs ref itself. seen stops a loop
// and a record needed twice from being synced twice.
func (s *Service) syncRecordWithDeps(ctx context.Context, pool *pgxpool.Pool, ref recordRef, actor string, seen map[recordRef]bool) (SyncResult, error) {
	var total SyncResult
	if seen[ref] {
		return total, nil
	}
	seen[ref] = true

	deps, err := recordDeps(ctx, pool, ref)
	if err != nil {
		return total, err
	}
	for _, dep := range deps {
		_, linked, err := GetMappingByLocal(ctx, pool, dep.Entity, dep.ID)
		if err != nil {
			return total, fmt.Errorf("quickbooks: check %s link: %w", dep.Entity, err)
		}
		if linked {
			continue
		}
		res, err := s.syncRecordWithDeps(ctx, pool, dep, actor, seen)
		total.add(res)
		// A dependency that vanished is not this record's problem: its own sync says
		// what is missing. Anything else (a sync already running, QuickBooks down) stops.
		if err != nil && !errors.Is(err, ErrRecordNotFound) {
			return total, err
		}
	}
	res, err := s.syncScoped(withRecordScope(ctx, ref.ID), pool, ref, actor)
	total.add(res)
	return total, err
}

// syncScoped runs the record's entity sync narrowed to it (see recordScope).
func (s *Service) syncScoped(ctx context.Context, pool *pgxpool.Pool, ref recordRef, actor string) (SyncResult, error) {
	switch ref.Entity {
	case EntityCustomer:
		return s.syncCustomers(ctx, pool, actor, nil)
	case EntityItem:
		return s.syncItems(ctx, pool, nil)
	case EntityInvoice:
		return s.syncInvoices(ctx, pool, nil)
	case EntityPayment:
		return s.syncPayments(ctx, pool, nil)
	case EntityCreditMemo:
		return s.syncCreditMemos(ctx, pool, nil)
	case EntityRefund:
		return s.syncRefunds(ctx, pool, nil)
	}
	return SyncResult{}, fmt.Errorf("%w: %q", ErrNotSyncableRecord, ref.Entity)
}

// recordDeps lists the records ref cannot be sent without, each once: a customer's
// parent; an invoice's or credit memo's customer and items; a payment's customer and
// invoices; a refund's customer. ErrRecordNotFound when ref itself does not exist.
func recordDeps(ctx context.Context, pool *pgxpool.Pool, ref recordRef) ([]recordRef, error) {
	var (
		deps  []recordRef
		found bool
		err   error
	)
	add := func(entity, id string) {
		if id != "" {
			deps = append(deps, recordRef{entity, id})
		}
	}
	addItems := func(lines []localInvoiceLine) {
		for _, ln := range lines {
			add(EntityItem, ln.ItemUUID)
		}
	}
	switch ref.Entity {
	case EntityCustomer:
		var l localCustomer
		if l, found, err = localCustomerByUUID(ctx, pool, ref.ID); found {
			add(EntityCustomer, l.ParentUUID)
		}
	case EntityItem:
		_, found, err = localItemByUUID(ctx, pool, ref.ID)
	case EntityInvoice:
		var l localInvoice
		if l, found, err = localInvoiceByUUID(ctx, pool, ref.ID); found {
			add(EntityCustomer, l.CustomerUUID)
			addItems(l.Lines)
		}
	case EntityPayment:
		var l localPayment
		if l, found, err = localPaymentByUUID(ctx, pool, ref.ID); found {
			add(EntityCustomer, l.CustomerUUID)
			for _, a := range l.Apps {
				add(EntityInvoice, a.InvoiceUUID)
			}
		}
	case EntityCreditMemo:
		var l localCreditMemo
		if l, found, err = localCreditMemoByUUID(ctx, pool, ref.ID); found {
			add(EntityCustomer, l.CustomerUUID)
			addItems(l.Lines)
		}
	case EntityRefund:
		var l localRefund
		if l, found, err = localRefundByUUID(ctx, pool, ref.ID); found {
			add(EntityCustomer, l.CustomerUUID)
		}
	default:
		return nil, fmt.Errorf("%w: %q", ErrNotSyncableRecord, ref.Entity)
	}
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrRecordNotFound
	}
	return deps, nil
}
