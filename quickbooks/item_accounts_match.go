package quickbooks

import (
	"context"
	"encoding/json"
	"fmt"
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
}

func foldKey(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// newAccountMatcher pairs the two charts. Each QuickBooks account is used at most
// once, and an active one is preferred over an inactive one.
func newAccountMatcher(locals []localAccount, qbos []qboAccount) *accountMatcher {
	m := &accountMatcher{toQBO: map[string]string{}, toLocal: map[string]localAccount{}, qboName: map[string]string{}}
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
