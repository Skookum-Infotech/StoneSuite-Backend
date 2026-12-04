package globalsearch

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/query"
)

func ptrF(v float64) *float64     { return &v }
func ptrT(v time.Time) *time.Time { return &v }

func TestAIFilterClauses(t *testing.T) {
	d1 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	d2 := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	today := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		spec    aiFilterSpec
		f       AIFilter
		ids     []string
		want    []query.Clause
		wantErr error
	}{
		{"empty", invoiceFilterSpec, AIFilter{}, nil, nil, nil},
		{"invoice status uses ids", invoiceFilterSpec, AIFilter{StatusCodes: []string{"SENT"}}, []string{"7"},
			[]query.Clause{{Field: "status", Op: query.OpIn, Value: []any{"7"}}}, nil},
		{"invoice status code unknown", invoiceFilterSpec, AIFilter{StatusCodes: []string{"CLSD"}}, nil, nil, ErrFilterUnsupported},
		{"order status uses codes", orderFilterSpec, AIFilter{StatusCodes: []string{"APPV", "SENT"}}, nil,
			[]query.Clause{{Field: "status_code", Op: query.OpIn, Value: []any{"APPV", "SENT"}}}, nil},
		{"customer", quoteFilterSpec, AIFilter{CustomerID: "12"}, nil,
			[]query.Clause{{Field: "customer_id", Op: query.OpEq, Value: "12"}}, nil},
		{"vendor on customer module", quoteFilterSpec, AIFilter{VendorUUID: "u"}, nil, nil, ErrFilterUnsupported},
		{"customer on po", purchaseOrderFilterSpec, AIFilter{CustomerID: "1"}, nil, nil, ErrFilterUnsupported},
		{"vendor on po", purchaseOrderFilterSpec, AIFilter{VendorUUID: "u"}, nil,
			[]query.Clause{{Field: "vendor_uuid", Op: query.OpEq, Value: "u"}}, nil},
		{"amount range", orderFilterSpec, AIFilter{AmountMin: ptrF(100), AmountMax: ptrF(500)}, nil,
			[]query.Clause{{Field: "grand_total", Op: query.OpGte, Value: 100.0}, {Field: "grand_total", Op: query.OpLte, Value: 500.0}}, nil},
		{"created range inclusive to", invoiceFilterSpec, AIFilter{DateField: AIFilterDateCreated, From: ptrT(d1), To: ptrT(d2)}, nil,
			[]query.Clause{{Field: "created_at", Op: query.OpGte, Value: "2026-11-01"}, {Field: "created_at", Op: query.OpLt, Value: "2026-12-01"}}, nil},
		{"due invoice", invoiceFilterSpec, AIFilter{DateField: AIFilterDateDue, From: ptrT(d1)}, nil,
			[]query.Clause{{Field: "due_date", Op: query.OpGte, Value: "2026-11-01"}}, nil},
		{"due quote", quoteFilterSpec, AIFilter{DateField: AIFilterDateDue, To: ptrT(d2)}, nil,
			[]query.Clause{{Field: "valid_until", Op: query.OpLte, Value: "2026-11-30"}}, nil},
		{"due so", orderFilterSpec, AIFilter{DateField: AIFilterDateDue, To: ptrT(d2)}, nil,
			[]query.Clause{{Field: "payment_due_date", Op: query.OpLte, Value: "2026-11-30"}}, nil},
		{"due po", purchaseOrderFilterSpec, AIFilter{DateField: AIFilterDateDue, To: ptrT(d2)}, nil,
			[]query.Clause{{Field: "expected_date", Op: query.OpLte, Value: "2026-11-30"}}, nil},
		{"bad date field", invoiceFilterSpec, AIFilter{DateField: "x", From: ptrT(d1)}, nil, nil, ErrFilterUnsupported},
		{"overdue invoice", invoiceFilterSpec, AIFilter{Overdue: true, Today: today}, nil,
			[]query.Clause{{Field: "due_date", Op: query.OpLt, Value: "2026-12-01"}, {Field: "balance_due", Op: query.OpGt, Value: 0.0}}, nil},
		{"unpaid invoice", invoiceFilterSpec, AIFilter{Unpaid: true}, nil,
			[]query.Clause{{Field: "balance_due", Op: query.OpGt, Value: 0.0}}, nil},
		{"unpaid quote", quoteFilterSpec, AIFilter{Unpaid: true}, nil, nil, ErrFilterUnsupported},
		{"overdue quote", quoteFilterSpec, AIFilter{Overdue: true, Today: today}, nil, nil, ErrFilterUnsupported},
		{"overdue po", purchaseOrderFilterSpec, AIFilter{Overdue: true, Today: today}, nil, nil, ErrFilterUnsupported},
		{"overdue without today", invoiceFilterSpec, AIFilter{Overdue: true}, nil, nil, ErrFilterUnsupported},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := aiFilterClauses(tc.spec, tc.f, tc.ids)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAIFilterClauses_ResolverKeysExist(t *testing.T) {
	// Every key a spec emits must be accepted by its module's Search; the
	// module resolvers are verified by their own suites, so here we only
	// assert that clause fields come from the documented key set.
	known := map[string]bool{"status": true, "status_code": true, "customer_id": true, "vendor_uuid": true,
		"grand_total": true, "created_at": true, "due_date": true, "valid_until": true,
		"payment_due_date": true, "expected_date": true, "balance_due": true}
	today := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, spec := range []aiFilterSpec{invoiceFilterSpec, quoteFilterSpec, orderFilterSpec, purchaseOrderFilterSpec} {
		f := AIFilter{StatusCodes: []string{"SENT"}, AmountMin: ptrF(1), DateField: AIFilterDateDue, From: ptrT(today), Overdue: spec.owed, Today: today}
		if spec.customerKey != "" {
			f.CustomerID = "1"
		}
		if spec.vendorKey != "" {
			f.VendorUUID = "u"
		}
		cl, err := aiFilterClauses(spec, f, []string{"1"})
		require.NoError(t, err)
		for _, c := range cl {
			assert.True(t, known[c.Field], c.Field)
		}
	}
}

func TestAIFilterRun_Paging(t *testing.T) {
	mk := func(n int) []AIFilterRow { return make([]AIFilterRow, n) }
	tests := []struct {
		name     string
		pages    [][]AIFilterRow
		limit    int
		wantLen  int
		wantMore bool
	}{
		{"single page", [][]AIFilterRow{mk(3)}, 10, 3, false},
		{"exact limit no more", [][]AIFilterRow{mk(5)}, 5, 5, false},
		{"over limit across pages", [][]AIFilterRow{mk(100), mk(100), mk(50)}, 150, 150, true},
		{"limit clamped", [][]AIFilterRow{mk(100), mk(100), mk(100), mk(100), mk(100), mk(100)}, 9999, AIFilterMaxRows, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			i := 0
			fetch := func(_ context.Context, req query.Request) ([]AIFilterRow, string, bool, error) {
				assert.Equal(t, query.MaxLimit, req.Limit)
				assert.Equal(t, []query.SortKey{{Field: "created_at", Dir: query.DirDesc}}, req.Sort)
				p := tc.pages[i]
				i++
				return p, "cur", i < len(tc.pages), nil
			}
			rows, more, err := aiFilterRun(context.Background(), nil, tc.limit, fetch)
			require.NoError(t, err)
			assert.Len(t, rows, tc.wantLen)
			assert.Equal(t, tc.wantMore, more)
		})
	}
}
