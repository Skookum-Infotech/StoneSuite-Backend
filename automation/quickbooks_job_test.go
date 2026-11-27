package automation

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/quickbooks"
)

type fakeQBO struct {
	res quickbooks.CustomerSyncResult
	err error
	sys bool
}

func (f *fakeQBO) AutoSyncCustomers(ctx context.Context, _ *pgxpool.Pool) (quickbooks.CustomerSyncResult, error) {
	f.sys = IsSystemActor(ctx)
	return f.res, f.err
}

func TestDefaultJobsIncludesQuickBooksSync(t *testing.T) {
	names := []string{}
	for _, j := range DefaultJobs(Deps{}) {
		names = append(names, j.Name())
	}
	assert.Contains(t, names, quickBooksSyncJobName)
}

func TestQuickBooksSyncRun(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name    string
		qbo     *fakeQBO
		want    Result
		wantErr bool
	}{
		{"not wired in does nothing", nil, Result{}, false},
		{"counts every change", &fakeQBO{res: quickbooks.CustomerSyncResult{Sent: 2, Received: 1, Imported: 3, Linked: 1, Skipped: 4, Failed: 5}},
			Result{Transitioned: 7, Skipped: 4, Failed: 5}, false},
		{"error is wrapped and the partial result kept", &fakeQBO{res: quickbooks.CustomerSyncResult{Sent: 1}, err: boom},
			Result{Transitioned: 1}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			deps := Deps{}
			if tc.qbo != nil {
				deps.QuickBooks = tc.qbo
			}
			got, err := (&QuickBooksSync{deps: deps}).Run(context.Background(), nil, JobEnv{})
			assert.Equal(t, tc.want, got)
			if tc.wantErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, boom)
			} else {
				assert.NoError(t, err)
			}
			if tc.qbo != nil {
				assert.True(t, tc.qbo.sys, "must run as the system actor")
			}
		})
	}
}
