package quickbooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// refundItemName is the QuickBooks item a StoneSuite refund (one figure, no item lines) is
// booked against, for the same reason as creditItemName. It is never synced as an item.
const refundItemName = "StoneSuite Refund"

// isPlaceholderItem reports whether name is one of the items this integration creates
// to carry a figure that has no item of its own.
func isPlaceholderItem(name string) bool {
	name = strings.TrimSpace(name)
	return strings.EqualFold(name, creditItemName) || strings.EqualFold(name, refundItemName)
}

// findItemID returns the id of the QuickBooks item with this name, or "" when there is none.
func (s *Service) findItemID(ctx context.Context, pool *pgxpool.Pool, name string) (string, error) {
	rows, err := s.Query(ctx, pool, "Item", "select * from Item where Name = "+qboQuote(name))
	if err != nil {
		return "", err
	}
	for _, raw := range rows {
		var q qboItem
		if err := json.Unmarshal(raw, &q); err != nil {
			return "", fmt.Errorf("quickbooks: decode item: %w", err)
		}
		return q.ID, nil
	}
	return "", nil
}

// firstAccountID returns the id of the first active QuickBooks account of the given
// AccountType ("Income", "Bank"), "" when there is none. Names containing prefer win.
func (s *Service) firstAccountID(ctx context.Context, pool *pgxpool.Pool, accountType, prefer string) (string, error) {
	rows, err := s.Query(ctx, pool, "Account", "select * from Account where AccountType = "+qboQuote(accountType)+" and Active = true")
	if err != nil {
		return "", err
	}
	first := ""
	for _, raw := range rows {
		var a struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return "", fmt.Errorf("quickbooks: decode account: %w", err)
		}
		if first == "" {
			first = a.ID
		}
		if prefer != "" && strings.Contains(strings.ToLower(a.Name), strings.ToLower(prefer)) {
			return a.ID, nil
		}
	}
	return first, nil
}

// createPlaceholderItem creates the named Service item on the first active income account.
func (s *Service) createPlaceholderItem(ctx context.Context, pool *pgxpool.Pool, name string) (string, error) {
	income, err := s.firstAccountID(ctx, pool, "Income", "")
	if err != nil {
		return "", err
	}
	if income == "" {
		return "", errors.New(reasonNoIncomeAcc)
	}
	var resp struct {
		Item qboItem `json:"Item"`
	}
	body := map[string]any{"Name": name, "Type": itemTypeService, "IncomeAccountRef": qboRef{Value: income}}
	if err := s.Call(ctx, pool, http.MethodPost, "item", nil, body, &resp); err != nil {
		return "", err
	}
	return resp.Item.ID, nil
}
