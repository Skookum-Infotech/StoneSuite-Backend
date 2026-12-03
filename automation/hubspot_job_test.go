package automation

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
)

type fakeHubSpot struct {
	err error
	sys bool
}

func (f *fakeHubSpot) AutoSync(ctx context.Context, _ *pgxpool.Pool) error {
	f.sys = IsSystemActor(ctx)
	return f.err
}

func TestDefaultJobsIncludesHubSpotSync(t *testing.T) {
	names := []string{}
	for _, j := range DefaultJobs(Deps{}) {
		names = append(names, j.Name())
	}
	assert.Contains(t, names, hubSpotSyncJobName)
}

func TestHubSpotSyncRun(t *testing.T) {
	_, err := (&HubSpotSync{}).Run(context.Background(), nil, JobEnv{})
	assert.NoError(t, err, "not wired in does nothing")

	ok := &fakeHubSpot{}
	_, err = (&HubSpotSync{deps: Deps{HubSpot: ok}}).Run(context.Background(), nil, JobEnv{})
	assert.NoError(t, err)
	assert.True(t, ok.sys, "must run as the system actor")

	boom := errors.New("boom")
	_, err = (&HubSpotSync{deps: Deps{HubSpot: &fakeHubSpot{err: boom}}}).Run(context.Background(), nil, JobEnv{})
	assert.ErrorIs(t, err, boom)
}
