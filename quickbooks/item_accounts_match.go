package quickbooks

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// qboAccount is the part of a QBO Account object account matching reads.
type qboAccount struct {
	ID       string `json:"Id"`
	Name     string `json:"Name"`
	AcctNum  string `json:"AcctNum"`
	Active   bool   `json:"Active"`
	FullName string `json:"FullyQualifiedName"`
}

// localAccount is a StoneSuite chart-of-accounts account.
type localAccount struct {
	ID   int
	UUID string
	Code string
	Name string
}

// accountMatcher pairs StoneSuite chart-of-accounts accounts with QuickBooks
// accounts so an item's income and expense accounts travel both ways. Accounts
// are never created or changed by the sync; a pair exists only when the account
// number (StoneSuite code = QuickBooks AcctNum) or, failing that, the name agrees.
type accountMatcher struct {
	toQBO   map[string]string       // StoneSuite account uuid -> QuickBooks id
	toLocal map[string]localAccount // QuickBooks id -> StoneSuite account
	qboName map[string]string       // QuickBooks id -> name, for messages
	locals  map[string]localAccount // StoneSuite account uuid -> account, matched or not, for messages
}

func foldKey(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// newAccountMatcher pairs the two charts. Each QuickBooks account is used at most
// once, and an active one is preferred over an inactive one.
func newAccountMatcher(locals []localAccount, qbos []qboAccount) *accountMatcher {
	m := &accountMatcher{
		toQBO: map[string]string{}, toLocal: map[string]localAccount{}, qboName: map[string]string{},
		locals: make(map[string]localAccount, len(locals)),
	}
	for _, l := range locals {
		m.locals[l.UUID] = l
	}
	byNum, byName := map[string][]qboAccount{}, map[string][]qboAccount{}
	for _, q := range qbos {
		m.qboName[q.ID] = q.Name
		if k := foldKey(q.AcctNum); k != "" {
			byNum[k] = append(byNum[k], q)
		}
		byName[foldKey(q.Name)] = append(byName[foldKey(q.Name)], q)
	}
	used := map[string]bool{}
	pick := func(cands []qboAccount) (qboAccount, bool) {
		for _, active := range []bool{true, false} {
			for _, q := range cands {
				if q.Active == active && !used[q.ID] {
					return q, true
				}
			}
		}
		return qboAccount{}, false
	}
	// Account numbers first, so a name shared by two accounts cannot steal a numbered match.
	for _, l := range locals {
		if foldKey(l.Code) == "" {
			continue
		}
		if q, ok := pick(byNum[foldKey(l.Code)]); ok {
			m.link(l, q, used)
		}
	}
	for _, l := range locals {
		if _, done := m.toQBO[l.UUID]; done {
			continue
		}
		if q, ok := pick(byName[foldKey(l.Name)]); ok {
			m.link(l, q, used)
		}
	}
	return m
}

func (m *accountMatcher) link(l localAccount, q qboAccount, used map[string]bool) {
	used[q.ID] = true
	m.toQBO[l.UUID] = q.ID
	m.toLocal[q.ID] = l
}

// describe names a StoneSuite account for a message: "Maintenance Revenue" (4105).
func (m *accountMatcher) describe(uuid string) string {
	l, ok := m.locals[uuid]
	switch {
	case !ok:
		return "that is no longer active"
	case l.Code != "":
		return fmt.Sprintf("%q (%s)", l.Name, l.Code)
	}
	return fmt.Sprintf("%q", l.Name)
}

// unmatchedReason says which of an item's accounts QuickBooks lacks, so the person
// knows what to add there or change here. It falls back to the general reason when
// every account on the item does have a counterpart.
func (m *accountMatcher) unmatchedReason(l localItem) string {
	var lacking []string
	for _, slot := range []struct{ label, uuid string }{{"income", l.IncomeUUID}, {"expense", l.ExpenseUUID}} {
		if slot.uuid != "" && m.toQBO[slot.uuid] == "" {
			lacking = append(lacking, slot.label+" account "+m.describe(slot.uuid))
		}
	}
	if len(lacking) == 0 {
		return unmatchedAccount
	}
	return "the " + strings.Join(lacking, " and the ") +
		" has no match in QuickBooks (accounts match by account number, then name): add it there, or pick another account"
}

// MatchedAccountIDs lists the StoneSuite chart-of-accounts accounts that QuickBooks
// has a counterpart for, so an item form can offer only accounts the item can be sent
// with. Empty when QuickBooks has none of them.
func (s *Service) MatchedAccountIDs(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	st, err := s.Status(ctx, pool)
	if err != nil {
		return nil, err
	}
	if !st.Connected {
		return nil, ErrNotConnected
	}
	m, err := loadAccountMatcher(ctx, s, pool)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(m.toQBO))
	for uuid := range m.toQBO {
		ids = append(ids, uuid)
	}
	sort.Strings(ids)
	return ids, nil
}

// loadAccountMatcher reads both charts and pairs them.
func loadAccountMatcher(ctx context.Context, s *Service, pool *pgxpool.Pool) (*accountMatcher, error) {
	rows, err := s.Query(ctx, pool, "Account", "select * from Account where Active in (true, false) ORDERBY Id")
	if err != nil {
		return nil, err
	}
	qbos := make([]qboAccount, 0, len(rows))
	for _, raw := range rows {
		var a qboAccount
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("quickbooks: decode account: %w", err)
		}
		qbos = append(qbos, a)
	}
	lr, err := pool.Query(ctx, `
		SELECT coa_account_id, coa_account_uuid::text, coa_account_code, coa_account_name
		FROM coa_account WHERE coa_account_deleted_at IS NULL AND coa_account_is_active`)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: list chart of accounts: %w", err)
	}
	defer lr.Close()
	var locals []localAccount
	for lr.Next() {
		var l localAccount
		if err := lr.Scan(&l.ID, &l.UUID, &l.Code, &l.Name); err != nil {
			return nil, fmt.Errorf("quickbooks: scan account: %w", err)
		}
		locals = append(locals, l)
	}
	if err := lr.Err(); err != nil {
		return nil, fmt.Errorf("quickbooks: list chart of accounts: %w", err)
	}
	return newAccountMatcher(locals, qbos), nil
}
