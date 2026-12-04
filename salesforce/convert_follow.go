package salesforce

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// followConversion links a record to the Account and Contact its Salesforce Lead was
// converted into by hand. StoneSuite's own stage does not move: conversion there has
// its own rules and approvals. A Lead this sync converted is already linked.
func (s *Service) followConversion(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord, lead sfRecord) error {
	account, err := chainLink(ctx, pool, ObjectAccount, r.UUID)
	if err != nil || account.SFID != "" {
		return err
	}
	linked, err := s.adoptConverted(ctx, pool, a, r, lead)
	if err != nil || !linked || r.TypeCode != typeLead {
		return err
	}
	s.logQuiet(ctx, pool, LogEntry{ObjectType: ObjectLead, Direction: DirectionPull, LocalID: r.UUID, SFID: lead.ID,
		Status: StatusSkipped, Message: r.label() + " was converted in Salesforce. It stays a lead here until you convert it in StoneSuite."})
	return nil
}

// adoptConverted links r to what a converted Lead became, taking both sides as in step
// so neither overwrites the other until somebody edits. linked is false when the
// Account no longer exists.
func (s *Service) adoptConverted(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord, lead sfRecord) (linked bool, err error) {
	for _, l := range []struct{ objectType, id string }{{ObjectContact, lead.ContactID}, {ObjectAccount, lead.AccountID}} {
		if l.id == "" {
			continue
		}
		rec, ok, err := a.read(ctx, l.objectType, l.id)
		if err != nil {
			return false, fmt.Errorf("read the converted %s: %w", l.objectType, err)
		}
		if !ok {
			if l.objectType == ObjectAccount {
				return false, nil
			}
			continue
		}
		snap := snapshot{Local: textProps(r.propsFor(l.objectType)), Remote: rec.Fields}
		delete(snap.Local, "Type") // the stage is StoneSuite's, so it is still to be sent
		if err := saveLink(ctx, pool, l.objectType, r.UUID, link{SFID: l.id, Snap: snap}); err != nil {
			return false, err
		}
		linked = linked || l.objectType == ObjectAccount
	}
	return linked, nil
}
