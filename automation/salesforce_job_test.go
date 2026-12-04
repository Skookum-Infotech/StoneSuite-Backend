package automation

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
)

type fakeSalesforce struct {
	err error
	sys bool
}

func (f *fakeSalesforce) AutoSync(ctx context.Context, _ *pgxpool.Pool) error {
	f.sys = IsSystemActor(ctx)
	return f.err
}

func TestDefaultJobsIncludesSalesforceSync(t *testing.T) {
	names := []string{}
	for _, j := range DefaultJobs(Deps{}) {
		names = append(names, j.Name())
	}
	assert.Contains(t, names, salesforceSyncJobName)
}

func TestSalesforceSyncRun(t *testing.T) {
	_, err := (&SalesforceSync{}).Run(context.Background(), nil, JobEnv{})
	assert.NoError(t, err, "not wired in does nothing")

	ok := &fakeSalesforce{}
	_, err = (&SalesforceSync{deps: Deps{Salesforce: ok}}).Run(context.Background(), nil, JobEnv{})
	assert.NoError(t, err)
	assert.True(t, ok.sys, "must run as the system actor")

	boom := errors.New("boom")
	_, err = (&SalesforceSync{deps: Deps{Salesforce: &fakeSalesforce{err: boom}}}).Run(context.Background(), nil, JobEnv{})
	assert.ErrorIs(t, err, boom)
}
