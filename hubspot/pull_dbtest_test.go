//go:build dbtest

package hubspot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/secret"
	"stonesuite-backend/syncrule"
)

const testHub = 33

// fakeHub is a HubSpot account held in memory: objects by "type/id", each property
// with when it was last set.
type fakeHub struct {
	mu      sync.Mutex
	nextID  int
	objects map[string]map[string]remoteField
	merged  map[string]string // merged-away contact id -> surviving id
	writes  int
}

// edit sets a contact property as a HubSpot user would.
func (f *fakeHub) edit(id, prop, value string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects["contacts/"+id][prop] = remoteField{value, time.Now()}
}

func (f *fakeHub) value(id, prop string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.objects["contacts/"+id][prop].Value
}

func (f *fakeHub) write(key string, props map[string]string) {
	f.writes++
	for p, v := range props {
		if old, ok := f.objects[key][p]; !ok || old.Value != v {
			f.objects[key][p] = remoteField{v, time.Now()}
		}
	}
}

func modifiedAt(obj map[string]remoteField) time.Time { return newestChange(obj) }

func (f *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if !strings.HasPrefix(r.URL.Path, "/crm/v3/objects/") {
		reply(map[string]any{}) // property definitions and associations
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/crm/v3/objects/"), "/")
	kind := parts[0]
	var body struct {
		Properties   json.RawMessage `json:"properties"`
		FilterGroups []struct {
			Filters []struct{ PropertyName, Operator, Value string }
		} `json:"filterGroups"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	props := map[string]string{}
	_ = json.Unmarshal(body.Properties, &props)

	switch {
	case len(parts) == 1: // create
		f.nextID++
		id := fmt.Sprint(f.nextID)
		f.objects[kind+"/"+id] = map[string]remoteField{}
		f.write(kind+"/"+id, props)
		reply(map[string]any{"id": id})
	case parts[1] == "search":
		results := []any{}
		filter := body.FilterGroups[0].Filters[0]
		for key, obj := range f.objects {
			if !strings.HasPrefix(key, kind+"/") {
				continue
			}
			at := modifiedAt(obj)
			match := obj[filter.PropertyName].Value == filter.Value
			if filter.PropertyName == propModified {
				match = fmt.Sprint(at.UnixMilli()) >= filter.Value
			}
			if match {
				results = append(results, map[string]any{"id": strings.TrimPrefix(key, kind+"/"),
					"properties": map[string]string{propModified: at.UTC().Format(time.RFC3339Nano)}})
			}
		}
		reply(map[string]any{"results": results})
	default:
		id := parts[1]
		if to, ok := f.merged[id]; ok && kind == "contacts" {
			id = to
		}
		obj, ok := f.objects[kind+"/"+id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPatch {
			f.write(kind+"/"+id, props)
		}
		plain, history := map[string]string{}, map[string]any{}
		for p, v := range obj {
			plain[p] = v.Value
			history[p] = []any{map[string]any{"value": v.Value, "timestamp": v.ChangedAt.UTC().Format(time.RFC3339Nano)}}
		}
		reply(map[string]any{"id": id, "properties": plain, "propertiesWithHistory": history})
	}
}

type pullEnv struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	svc  *Service
	hub  *fakeHub
}

func newPullEnv(t *testing.T) *pullEnv {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB-backed test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	cipher, err := secret.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(t, err)
	token, err := cipher.Encrypt("tok")
	require.NoError(t, err)

	e := &pullEnv{t: t, ctx: ctx, pool: pool, hub: &fakeHub{objects: map[string]map[string]remoteField{}, merged: map[string]string{}}}
	e.svc = NewService(testClient(t, e.hub.ServeHTTP), cipher)
	clean := func() {
		for _, table := range []string{"hs_connection", "hs_entity_map", "hs_webhook_event", "hs_sync_log", "integration_sync_rule"} {
			e.exec(`DELETE FROM ` + table)
		}
		e.exec(`DELETE FROM customer WHERE customer_name LIKE 'HSPull%' OR customer_contact_email LIKE '%@hspull.test'`)
	}
	clean()
	t.Cleanup(clean)
	e.exec(`INSERT INTO hs_connection (id, hub_id, access_token_enc, refresh_token_enc, access_expires_at)
		VALUES (1, $1, $2, $2, NOW() + INTERVAL '1 hour')`, testHub, token)
	return e
}

func (e *pullEnv) exec(sql string, args ...any) {
	e.t.Helper()
	_, err := e.pool.Exec(e.ctx, sql, args...)
	require.NoError(e.t, err)
}

// record inserts one CRM record and returns its uuid.
func (e *pullEnv) record(typeCode, name, email string) string {
	e.t.Helper()
	var uuid string
	require.NoError(e.t, e.pool.QueryRow(e.ctx, `
		INSERT INTO customer (record_type, customer_name, customer_authorized_person_fname, customer_authorized_person_lname,
			customer_contact_email, customer_primary_phonenum, customer_addr_country, customer_addr_state)
		SELECT rt.record_type_id, $2, 'Jane', 'Doe', $3, '555-0100', s.state_country_id, s.state_id
		FROM lkp_record_type rt, lkp_state s JOIN lkp_country k ON k.country_id = s.state_country_id
		WHERE rt.record_type_code = $1 AND k.country_code2 = 'US' AND s.state_code = 'TX'
		RETURNING customer_uuid::text`, typeCode, name, email).Scan(&uuid))
	return uuid
}

func (e *pullEnv) sync() SyncResult {
	e.t.Helper()
	res, err := e.svc.SyncAll(e.ctx, e.pool)
	require.NoError(e.t, err)
	return res
}

func (e *pullEnv) contactOf(uuid string) string {
	e.t.Helper()
	id, err := chainMapping(e.ctx, e.pool, ObjectContact, uuid)
	require.NoError(e.t, err)
	require.NotEmpty(e.t, id)
	return id
}

func (e *pullEnv) load(uuid string) localRecord {
	e.t.Helper()
	r, err := latestStage(e.ctx, e.pool, uuid)
	require.NoError(e.t, err)
	return r
}

// notify queues and drains a webhook event for one contact.
func (e *pullEnv) notify(ev WebhookEvent) PullResult {
	e.t.Helper()
	_, err := QueueWebhookEvents(e.ctx, e.pool, []WebhookEvent{ev})
	require.NoError(e.t, err)
	res, err := e.svc.DrainWebhookEvents(e.ctx, e.pool)
	require.NoError(e.t, err)
	return res
}

func TestPullLeadByWebhookDoesNotEchoBack(t *testing.T) {
	e := newPullEnv(t)
	lead := e.record(typeLead, "HSPull Acme", "jane@hspull.test")
	e.sync()
	id := e.contactOf(lead)
	e.hub.edit(id, propPhone, "555-0199")
	e.hub.edit(id, propState, "California")
	e.hub.edit(id, propCompany, "HSPull Acme Ltd")

	res := e.notify(WebhookEvent{HubID: fmt.Sprint(testHub), HSID: id})
	assert.Equal(t, PullResult{Received: 1}, res)
	got := e.load(lead)
	assert.Equal(t, "555-0199", got.Phone)
	assert.Equal(t, "CA", got.State)
	assert.Equal(t, "HSPull Acme Ltd", got.Name)

	writes := e.hub.writes
	again := e.sync()
	assert.Zero(t, again.Received)
	assert.Zero(t, again.Updated)
	assert.Equal(t, writes, e.hub.writes, "a pulled edit is not pushed back")
}

func TestSyncNowFindsHubSpotEditsWithoutAWebhook(t *testing.T) {
	e := newPullEnv(t)
	lead := e.record(typeLead, "HSPull Poll", "poll@hspull.test")
	e.sync()
	e.hub.edit(e.contactOf(lead), propCity, "Austin")
	assert.Equal(t, 1, e.sync().Received)
	assert.Equal(t, "Austin", e.load(lead).City)
}

func TestLatestEditWinsPerField(t *testing.T) {
	e := newPullEnv(t)
	lead := e.record(typeLead, "HSPull Both", "both@hspull.test")
	e.sync()
	id := e.contactOf(lead)
	e.hub.edit(id, propPhone, "555-0111") // then StoneSuite edits the phone
	time.Sleep(20 * time.Millisecond)
	e.exec(`UPDATE customer SET customer_primary_phonenum = '555-0222', customer_edited_at = clock_timestamp() WHERE customer_uuid = $1::uuid`, lead)
	time.Sleep(20 * time.Millisecond)
	e.hub.edit(id, propCity, "Austin") // and HubSpot edits the city after that

	e.sync()
	got := e.load(lead)
	assert.Equal(t, "555-0222", got.Phone)
	assert.Equal(t, "Austin", got.City)
	assert.Equal(t, "555-0222", e.hub.value(id, propPhone), "StoneSuite's later edit is sent in the same run")
}

func TestCustomerPullObeysTheSyncRule(t *testing.T) {
	e := newPullEnv(t)
	told := 0
	e.svc.WithCustomerPulledHook(func(*pgxpool.Pool) { told++ })
	cust := e.record(typeCustomer, "HSPull Cust", "cust@hspull.test")
	e.sync()
	id := e.contactOf(cust)
	ev := WebhookEvent{HubID: fmt.Sprint(testHub), HSID: id}

	require.NoError(t, syncrule.Set(e.ctx, e.pool, syncrule.EntityCustomer, syncrule.SourceNone, ""))
	e.hub.edit(id, propPhone, "555-0333")
	assert.Equal(t, PullResult{Skipped: 1}, e.notify(ev))
	assert.Equal(t, "555-0100", e.load(cust).Phone)
	assert.Zero(t, told)

	require.NoError(t, syncrule.Set(e.ctx, e.pool, syncrule.EntityCustomer, syncrule.SourceAuto, ""))
	assert.Equal(t, PullResult{Received: 1}, e.notify(ev), "HubSpot alone is connected, so Automatic means HubSpot")
	assert.Equal(t, "555-0333", e.load(cust).Phone)
	assert.Equal(t, 1, told, "QuickBooks is told about the customer")
}

func TestCustomerRenameToATakenNameIsRefused(t *testing.T) {
	e := newPullEnv(t)
	e.record(typeCustomer, "HSPull Taken", "taken@hspull.test")
	cust := e.record(typeCustomer, "HSPull Other", "other@hspull.test")
	e.sync()
	id := e.contactOf(cust)
	e.hub.edit(id, propCompany, "hspull taken")
	assert.Equal(t, PullResult{Skipped: 1}, e.notify(WebhookEvent{HubID: fmt.Sprint(testHub), HSID: id}))
	assert.Equal(t, "HSPull Other", e.load(cust).Name)
}

func TestMergedAndDeletedContacts(t *testing.T) {
	e := newPullEnv(t)
	lead := e.record(typeLead, "HSPull Merge", "merge@hspull.test")
	e.sync()
	old := e.contactOf(lead)
	e.hub.mu.Lock()
	e.hub.objects["contacts/900"] = e.hub.objects["contacts/"+old]
	delete(e.hub.objects, "contacts/"+old)
	e.hub.merged[old] = "900"
	e.hub.mu.Unlock()
	e.hub.edit("900", propCity, "Reno")
	hub := fmt.Sprint(testHub)
	assert.Equal(t, PullResult{Received: 1}, e.notify(WebhookEvent{HubID: hub, HSID: old, MergedInto: "900"}))
	assert.Equal(t, "900", e.contactOf(lead))
	assert.Equal(t, "Reno", e.load(lead).City)

	e.hub.mu.Lock()
	delete(e.hub.objects, "contacts/900")
	e.hub.mu.Unlock()
	assert.Equal(t, PullResult{Skipped: 1}, e.notify(WebhookEvent{HubID: hub, HSID: "900"}))
	assert.Equal(t, "Reno", e.load(lead).City, "the StoneSuite record is kept")
	assert.Zero(t, e.sync().Created, "a contact deleted in HubSpot is not made again by itself")
}

func TestQueueIgnoresStrangersAndRespectsTheSwitch(t *testing.T) {
	e := newPullEnv(t)
	lead := e.record(typeLead, "HSPull Queue", "queue@hspull.test")
	e.sync()
	id := e.contactOf(lead)
	n, err := QueueWebhookEvents(e.ctx, e.pool, []WebhookEvent{
		{HubID: fmt.Sprint(testHub), HSID: "777"}, // no record here
		{HubID: "44", HSID: id},                   // another HubSpot account
	})
	require.NoError(t, err)
	assert.Zero(t, n)

	require.NoError(t, e.svc.SetAutoSync(e.ctx, e.pool, false))
	e.hub.edit(id, propCity, "Waco")
	assert.Zero(t, e.notify(WebhookEvent{HubID: fmt.Sprint(testHub), HSID: id}), "automatic sync is off")
	assert.Equal(t, 1, e.sync().Received, "the event waited for Sync now")
}
