package controllers

import (
	"context"
	"fmt"
	"time"

	"stonesuite-backend/authz"
	"stonesuite-backend/proposedaction"
	"stonesuite-backend/purchaseorder"
	"stonesuite-backend/quote"
	"stonesuite-backend/replenishment"
)

// WithProposedActions wires the proposal registry and TTL the propose templates use; unset, those templates fall through.
func (h *AIOps) WithProposedActions(reg *proposedaction.Registry, ttl time.Duration) *AIOps {
	h.proposedRegistry = reg
	h.proposedTTL = ttl
	return h
}

// newProposeDeps wires the propose seams to the request's pool and caller.
func (h *AIOps) newProposeDeps(pa preparedAsk) proposeDeps {
	if h.proposedRegistry == nil {
		return proposeDeps{}
	}
	store := proposedaction.NewStore(pa.pool, h.proposedRegistry, h.proposedTTL)
	return proposeDeps{
		staleQuotes: func(ctx context.Context, scope authz.Scope, cutoff time.Time, limit int) ([]quote.StaleQuote, error) {
			return quote.StaleSent(ctx, pa.pool, string(scope), pa.identityID, cutoff, limit)
		},
		loadReplenishment: func(ctx context.Context, now time.Time) (replenishment.Result, error) {
			return replenishment.LoadItems(ctx, pa.pool, now)
		},
		lastVendors: func(ctx context.Context, ids []string) (map[string]purchaseorder.LastVendor, error) {
			return purchaseorder.LastVendorForItems(ctx, pa.pool, ids)
		},
		canCreate: func(ctx context.Context, resource authz.Resource) (bool, error) {
			d, err := authz.Check(ctx, pa.pool, pa.identityID, resource, authz.ActionCreate)
			if err != nil {
				return false, fmt.Errorf("check %s create: %w", resource, err)
			}
			return d.Allowed, nil
		},
		canReorder: func(ctx context.Context) (bool, error) {
			d, err := authz.Check(ctx, pa.pool, pa.identityID, authz.ResourceReplenishment, authz.ActionRead)
			if err != nil {
				return false, fmt.Errorf("check replenishment read: %w", err)
			}
			return d.Allowed && d.Scope == authz.ScopeAll, nil
		},
		countRecent: func(ctx context.Context, since time.Time) (int, error) {
			return store.CountSince(ctx, pa.pool, pa.identityID, since)
		},
		propose: func(ctx context.Context, p proposedaction.Proposal) (string, error) {
			return store.Propose(ctx, pa.pool, p)
		},
	}
}
