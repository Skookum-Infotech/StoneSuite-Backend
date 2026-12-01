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
	res quickbooks.SyncResult
	err error
	sys bool
	// drained is what the webhook queue yields, and drainErr how it fails.
	drained    quickbooks.SyncResult
	drainErr   error
	drainFirst bool
	syncRan    bool
}

func (f *fakeQBO) AutoSync(ctx context.Context, _ *pgxpool.Pool) (quickbooks.SyncResult, error) {
	f.sys = IsSystemActor(ctx)
	f.syncRan = true
	return f.res, f.err
}

func (f *fakeQBO) DrainWebhookEvents(ctx context.Context, _ *pgxpool.Pool) (quickbooks.SyncResult, error) {
	f.drainFirst = !f.syncRan
	return f.drained, f.drainErr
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
		{"counts every change", &fakeQBO{res: quickbooks.SyncResult{Sent: 2, Received: 1, Imported: 3, Linked: 1, Skipped: 4, Failed: 5}},
			Result{Transitioned: 7, Skipped: 4, Failed: 5}, false},
		{"error is wrapped and the partial result kept", &fakeQBO{res: quickbooks.SyncResult{Sent: 1}, err: boom},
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

func TestQuickBooksSyncDrainsWebhookQueueFirst(t *testing.T) {
	qbo := &fakeQBO{
		drained: quickbooks.SyncResult{Received: 2},
		res:     quickbooks.SyncResult{Sent: 1, Skipped: 3},
	}
	got, err := (&QuickBooksSync{deps: Deps{QuickBooks: qbo}}).Run(context.Background(), nil, JobEnv{})
	require.NoError(t, err)
	assert.True(t, qbo.drainFirst, "queued webhook events are pulled before the full sync")
	assert.Equal(t, Result{Transitioned: 3, Skipped: 3}, got, "both runs' counts are reported")
}

func TestQuickBooksSyncRunsFullSyncWhenTheQueueIsStuck(t *testing.T) {
	qbo := &fakeQBO{drainErr: errors.New("queue is wedged"), res: quickbooks.SyncResult{Sent: 2}}
	got, err := (&QuickBooksSync{deps: Deps{QuickBooks: qbo}}).Run(context.Background(), nil, JobEnv{})
	require.NoError(t, err, "a stuck queue must not stop the sync that would fix it")
	assert.True(t, qbo.syncRan)
	assert.Equal(t, Result{Transitioned: 2}, got)
}
