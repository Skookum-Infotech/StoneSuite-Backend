//go:build dbtest

package salesforce

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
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

// fakeOrg is a Salesforce org held in memory: records by "Lead/id".
type fakeOrg struct {
	mu      sync.Mutex
	nextID  int
	records map[string]map[string]any
	stamps  map[string]time.Time
	writes  int
	// failContacts makes every Contact write fail, to test a half-finished push.
	failContacts bool
}

func (f *fakeOrg) put(key string, props map[string]any) {
	if f.records[key] == nil {
		f.records[key] = map[string]any{"CreatedDate": time.Now().UTC().Format(sfTimeLayout), "IsConverted": false}
	}
	for k, v := range props {
		f.records[key][k] = v
	}
	f.stamps[key] = time.Now()
}

func (f *fakeOrg) add(kind string, props map[string]any) string {
	f.nextID++
	id := fmt.Sprintf("%s%d", kind[:1], f.nextID)
	f.put(kind+"/"+id, props)
	return id
}

// edit changes a record as a Salesforce user would.
func (f *fakeOrg) edit(kind, id string, props map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.put(kind+"/"+id, props)
}

func (f *fakeOrg) value(kind, id, field string) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.records[kind+"/"+id][field]
}

func (f *fakeOrg) count(kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for k := range f.records {
		if strings.HasPrefix(k, kind+"/") {
			n++
		}
	}
	return n
}

func (f *fakeOrg) convert(leadID string) (accountID, contactID string) {
	l := f.records["Lead/"+leadID]
	accountID = f.add("Account", map[string]any{"Name": l["Company"], "Phone": l["Phone"]})
	contactID = f.add("Contact", map[string]any{"LastName": l["LastName"], "Email": l["Email"], "Phone": l["Phone"], "AccountId": accountID})
	f.put("Lead/"+leadID, map[string]any{"IsConverted": true, "ConvertedAccountId": accountID, "ConvertedContactId": contactID})
	return accountID, contactID
}

func (f *fakeOrg) answer(key string) map[string]any {
	_, id, _ := strings.Cut(key, "/")
	out := map[string]any{"Id": id}
	for k, v := range f.records[key] {
		out[k] = v
	}
	at := f.stamps[key].UTC().Format(sfTimeLayout)
	out["LastModifiedDate"], out["SystemModstamp"] = at, at
	return out
}

var (
	fromPattern  = regexp.MustCompile(`FROM (\w+) WHERE`)
	sincePattern = regexp.MustCompile(`SystemModstamp >= (\S+)`)
	emailPattern = regexp.MustCompile(`Email = '([^']*)'`)
	leadPattern  = regexp.MustCompile(`<urn:leadId>(\w+)</urn:leadId>`)
)

func (f *fakeOrg) query(soql string) []any {
	kind := fromPattern.FindStringSubmatch(soql)[1]
	if kind == "LeadStatus" {
		return []any{map[string]any{"MasterLabel": "Closed - Converted"}}
	}
	keys := []string{}
	for k := range f.records {
		if !strings.HasPrefix(k, kind+"/") {
			continue
		}
		if m := sincePattern.FindStringSubmatch(soql); m != nil {
			since, _ := time.Parse(soqlTimeLayout, m[1])
			if f.stamps[k].Before(since) {
				continue
			}
		}
		if m := emailPattern.FindStringSubmatch(soql); m != nil && (f.records[k]["Email"] != m[1] || f.records[k]["IsConverted"] == true) {
			continue
		}
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int { return f.stamps[a].Compare(f.stamps[b]) })
	out := []any{}
	for _, k := range keys {
		out = append(out, f.answer(k))
	}
	return out
}

// refusedPlace is the address field a write breaks the org's country and state lists
// with, as orgs with Salesforce's State and Country Picklists do; "" when it is fine.
func (f *fakeOrg) refusedPlace(kind string, old, props map[string]any) string {
	prefix := geoPrefix[strings.ToLower(kind)]
	value := func(field string) string {
		v, sent := props[prefix+field]
		if !sent {
			v = old[prefix+field]
		}
		text, _ := v.(string)
		return text
	}
	country, state := value(fCountry), value(fState)
	switch {
	case country != "" && !slices.Contains([]string{"United States", "Canada", "Mexico"}, country):
		return prefix + fCountry
	case state != "" && (country == "" || !slices.Contains([]string{"California", "Texas", "Ontario"}, state)):
		return prefix + fState
	}
	return ""
}

func (f *fakeOrg) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	body, _ := io.ReadAll(r.Body)
	switch {
	case r.URL.Path == soqlPath:
		reply(map[string]any{"records": f.query(r.URL.Query().Get("q"))})
		return
	case r.URL.Path == convertSoapPath:
		f.writes++
		account, contact := f.convert(leadPattern.FindStringSubmatch(string(body))[1])
		_, _ = fmt.Fprintf(w, `<Envelope><Body><convertLeadResponse><result><accountId>%s</accountId><contactId>%s</contactId><success>true</success></result></convertLeadResponse></Body></Envelope>`, account, contact)
		return
	}
	kind, id, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/services/data/"+apiVersion+"/sobjects/"), "/")
	props := map[string]any{}
	_ = json.Unmarshal(body, &props)
	if r.Method != http.MethodGet {
		f.writes++
		if kind == "Contact" && f.failContacts {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	key := kind + "/" + id
	if field := f.refusedPlace(kind, f.records[key], props); field != "" {
		w.WriteHeader(http.StatusBadRequest)
		reply([]any{map[string]any{"message": "not in the list", "errorCode": codeFieldIntegrity, "fields": []string{field}}})
		return
	}
	if r.Method == http.MethodPost {
		w.WriteHeader(http.StatusCreated)
		reply(map[string]any{"id": f.add(kind, props), "success": true})
		return
	}
	if _, ok := f.records[key]; !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method == http.MethodPatch {
		if f.records[key]["IsConverted"] == true {
			w.WriteHeader(http.StatusBadRequest) // CANNOT_UPDATE_CONVERTED_LEAD
			return
		}
		f.put(key, props)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	reply(f.answer(key))
}

type env struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	svc  *Service
	org  *fakeOrg
}

func newEnv(t *testing.T) *env {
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

	e := &env{t: t, ctx: ctx, pool: pool, org: &fakeOrg{records: map[string]map[string]any{}, stamps: map[string]time.Time{}}}
	client := testClient(t, e.org.ServeHTTP)
	e.svc = NewService(client, cipher)
	clean := func() {
		for _, table := range []string{"sf_connection", "sf_entity_map", "sf_sync_log", "integration_sync_rule"} {
			e.exec(`DELETE FROM ` + table)
		}
		e.exec(`DELETE FROM customer_history WHERE customer_id IN (SELECT customer_id FROM customer WHERE customer_name LIKE 'SFPull%')`)
		e.exec(`UPDATE customer SET customer_parent_id = NULL WHERE customer_name LIKE 'SFPull%'`)
		e.exec(`DELETE FROM customer WHERE customer_name LIKE 'SFPull%'`)
	}
	clean()
	t.Cleanup(clean)
	e.exec(`INSERT INTO sf_connection (id, org_id, instance_url, access_token_enc, refresh_token_enc, access_expires_at, import_since)
		VALUES (1, 'org', $1, $2, $2, NOW() + INTERVAL '1 hour', NOW() - INTERVAL '1 minute')`, client.base, token)
	return e
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	_, err := e.pool.Exec(e.ctx, sql, args...)
	require.NoError(e.t, err)
}

// record inserts one CRM record, converted from parent when that is set.
func (e *env) record(typeCode, name, email, parent string) string {
	e.t.Helper()
	var uuid string
	require.NoError(e.t, e.pool.QueryRow(e.ctx, `
		INSERT INTO customer (record_type, customer_name, customer_authorized_person_fname, customer_authorized_person_lname,
			customer_contact_email, customer_primary_phonenum, customer_parent_id)
		SELECT record_type_id, $2, 'Jane', 'Doe', $3, '555-0100',
			(SELECT customer_id FROM customer WHERE customer_uuid::text = $4)
		FROM lkp_record_type WHERE record_type_code = $1 RETURNING customer_uuid::text`, typeCode, name, email, parent).Scan(&uuid))
	return uuid
}

func (e *env) sync() SyncResult {
	e.t.Helper()
	res, err := e.svc.SyncAll(e.ctx, e.pool)
	require.NoError(e.t, err)
	return res
}

func (e *env) idOf(objectType, uuid string) string {
	e.t.Helper()
	l, err := chainLink(e.ctx, e.pool, objectType, uuid)
	require.NoError(e.t, err)
	return l.SFID
}

func (e *env) load(uuid string) localRecord {
	e.t.Helper()
	r, err := latestStage(e.ctx, e.pool, uuid)
	require.NoError(e.t, err)
	return r
}

func TestUnchangedLeadIsNotSentAgain(t *testing.T) {
	e := newEnv(t)
	e.record(typeLead, "SFPull Once", "once@sfpull.test", "")
	assert.Equal(t, 1, e.sync().Created)
	writes := e.org.writes
	assert.Equal(t, SyncResult{Unchanged: 1}, e.sync())
	assert.Equal(t, writes, e.org.writes)
}

func TestLeadEditComesBackAndDoesNotBounce(t *testing.T) {
	e := newEnv(t)
	lead := e.record(typeLead, "SFPull Acme", "jane@sfpull.test", "")
	e.sync()
	id := e.idOf(ObjectLead, lead)
	e.org.edit("Lead", id, map[string]any{"Phone": "555-0199", "State": "California", "Country": "United States", "Company": "SFPull Acme Ltd"})
	writes := e.org.writes
	assert.Equal(t, 1, e.sync().Received)
	got := e.load(lead)
	assert.Equal(t, "555-0199", got.Phone)
	assert.Equal(t, "California", got.State)
	assert.Equal(t, "SFPull Acme Ltd", got.Name)
	assert.Equal(t, SyncResult{Unchanged: 1}, e.sync())
	assert.Equal(t, writes, e.org.writes, "a pulled edit is not pushed back")
	assert.Equal(t, "California", e.org.value("Lead", id, "State"))
}

func TestEditsToDifferentFieldsBothSurvive(t *testing.T) {
	e := newEnv(t)
	lead := e.record(typeLead, "SFPull Both", "both@sfpull.test", "")
	e.sync()
	id := e.idOf(ObjectLead, lead)
	e.org.edit("Lead", id, map[string]any{"City": "Austin", "Phone": "555-0111"})
	time.Sleep(20 * time.Millisecond)
	e.exec(`UPDATE customer SET customer_primary_phonenum = '555-0222', customer_edited_at = clock_timestamp() WHERE customer_uuid = $1::uuid`, lead)
	e.sync()
	got := e.load(lead)
	assert.Equal(t, "Austin", got.City, "only Salesforce changed the city")
	assert.Equal(t, "555-0222", got.Phone, "both changed the phone and StoneSuite's edit is later")
	assert.Equal(t, "555-0222", e.org.value("Lead", id, "Phone"))
	assert.Equal(t, "Austin", e.org.value("Lead", id, "City"))
}

func TestTooLongValueIsKeptInSalesforce(t *testing.T) {
	e := newEnv(t)
	lead := e.record(typeLead, "SFPull Long", "long@sfpull.test", "")
	e.sync()
	id := e.idOf(ObjectLead, lead)
	long := strings.Repeat("9", maxPhone+1)
	e.org.edit("Lead", id, map[string]any{"Phone": long, "City": "Reno"})
	e.sync()
	e.sync()
	assert.Equal(t, "555-0100", e.load(lead).Phone)
	assert.Equal(t, "Reno", e.load(lead).City)
	assert.Equal(t, long, e.org.value("Lead", id, "Phone"), "the refused value is not overwritten")
}

func TestNewSalesforceLeadIsImportedOnce(t *testing.T) {
	e := newEnv(t)
	e.org.edit("Lead", "new1", map[string]any{"FirstName": "Bob", "LastName": "Lee", "Company": "SFPull New",
		"Email": "bob@sfpull.test", "State": "TX", "Country": "US"})
	e.org.edit("Lead", "old1", map[string]any{"LastName": "Old", "Company": "SFPull Old",
		"CreatedDate": time.Now().Add(-48 * time.Hour).UTC().Format(sfTimeLayout)})
	told := 0
	e.svc.WithPulledHooks(nil, func(*pgxpool.Pool) { told++ })
	res := e.sync()
	assert.Equal(t, SyncResult{Imported: 1, Unchanged: 1}, res)
	assert.Equal(t, 1, told)
	assert.Zero(t, e.org.writes, "nothing is sent back")
	var name, first, number, stage string
	var owned int
	require.NoError(t, e.pool.QueryRow(e.ctx, `
		SELECT c.customer_name, c.customer_authorized_person_fname, c.customer_doc_num, rt.record_type_code,
			(SELECT COUNT(*) FROM customer WHERE customer_name LIKE 'SFPull%')
		FROM customer c JOIN lkp_record_type rt ON rt.record_type_id = c.record_type
		WHERE c.customer_contact_email = 'bob@sfpull.test'`).Scan(&name, &first, &number, &stage, &owned))
	assert.Equal(t, []string{"SFPull New", "Bob", typeLead}, []string{name, first, stage})
	assert.NotEmpty(t, number)
	assert.Equal(t, 1, owned, "a Lead from before the connection is left alone")
	assert.Zero(t, e.sync().Imported)
}

func TestLeadWithAKnownEmailIsNotImported(t *testing.T) {
	e := newEnv(t)
	cust := e.record(typeCustomer, "SFPull Known", "known@sfpull.test", "")
	lead := e.record(typeLead, "SFPull Join", "join@sfpull.test", "")
	e.org.edit("Lead", "dup1", map[string]any{"LastName": "Doe", "Company": "Other", "Email": "known@sfpull.test"})
	e.org.edit("Lead", "join1", map[string]any{"LastName": "Doe", "Company": "Other", "Email": "join@sfpull.test"})
	assert.Zero(t, e.sync().Imported)
	assert.Zero(t, e.sync().Imported)
	assert.NotEmpty(t, e.idOf(ObjectContact, cust))
	assert.Equal(t, "join1", e.idOf(ObjectLead, lead), "an unlinked StoneSuite lead joins the Salesforce one")
	var notes int
	require.NoError(t, e.pool.QueryRow(e.ctx, `SELECT COUNT(*) FROM sf_sync_log WHERE sf_id = 'dup1'`).Scan(&notes))
	assert.Equal(t, 1, notes, "said once, not on every sync")
}

func TestTwoLeadsWithOneEmailDoNotShareALead(t *testing.T) {
	e := newEnv(t)
	a := e.record(typeLead, "SFPull A", "same@sfpull.test", "")
	b := e.record(typeLead, "SFPull B", "same@sfpull.test", "")
	e.sync()
	assert.NotEqual(t, e.idOf(ObjectLead, a), e.idOf(ObjectLead, b))
	assert.Zero(t, e.sync().Received)
}

func TestProspectConvertsTheLeadOnceEvenWhenAStepFails(t *testing.T) {
	e := newEnv(t)
	lead := e.record(typeLead, "SFPull Conv", "conv@sfpull.test", "")
	e.sync()
	pros := e.record(typeProspect, "SFPull Conv", "conv@sfpull.test", lead)
	e.org.failContacts = true
	assert.Equal(t, 1, e.sync().Failed)
	account := e.idOf(ObjectAccount, pros)
	require.NotEmpty(t, account, "the conversion is remembered")
	e.org.failContacts = false
	res := e.sync()
	assert.Zero(t, res.Failed)
	assert.Equal(t, account, e.idOf(ObjectAccount, pros))
	assert.Equal(t, 1, e.org.count("Account"))
	assert.Equal(t, 1, e.org.count("Contact"))
	assert.Equal(t, accountTypeProspect, e.org.value("Account", account, "Type"))

	cust := e.record(typeCustomer, "SFPull Conv", "conv@sfpull.test", pros)
	e.sync()
	assert.Equal(t, account, e.idOf(ObjectAccount, cust))
	assert.Equal(t, accountTypeCustomer, e.org.value("Account", account, "Type"))

	// An edit on either object reaches StoneSuite, and from there the other one.
	e.org.edit("Account", account, map[string]any{"Phone": "555-0777", "BillingCity": "Waco"})
	assert.Equal(t, 1, e.sync().Received)
	assert.Equal(t, "555-0777", e.load(cust).Phone)
	contact := e.idOf(ObjectContact, cust)
	assert.Equal(t, "555-0777", e.org.value("Contact", contact, "Phone"))
	assert.Equal(t, "Waco", e.org.value("Contact", contact, "MailingCity"))
	assert.Equal(t, SyncResult{Unchanged: 1}, e.sync())
}

func TestLeadConvertedInSalesforceIsFollowed(t *testing.T) {
	e := newEnv(t)
	lead := e.record(typeLead, "SFPull Hand", "hand@sfpull.test", "")
	e.sync()
	e.org.mu.Lock()
	account, contact := e.org.convert(e.idOf(ObjectLead, lead))
	e.org.mu.Unlock()
	assert.Zero(t, e.sync().Failed)
	assert.Equal(t, typeLead, e.load(lead).TypeCode, "the stage is StoneSuite's to change")
	assert.Equal(t, account, e.idOf(ObjectAccount, lead))

	e.exec(`UPDATE customer SET customer_primary_phonenum = '555-0444', customer_edited_at = clock_timestamp() WHERE customer_uuid = $1::uuid`, lead)
	assert.Equal(t, 1, e.sync().Updated)
	assert.Equal(t, "555-0444", e.org.value("Contact", contact, "Phone"))

	e.record(typeProspect, "SFPull Hand", "hand@sfpull.test", lead)
	assert.Zero(t, e.sync().Failed)
	assert.Equal(t, accountTypeProspect, e.org.value("Account", account, "Type"))
	assert.Equal(t, 1, e.org.count("Account"))
}

func TestCustomerPullObeysTheSyncRule(t *testing.T) {
	e := newEnv(t)
	told := 0
	e.svc.WithPulledHooks(func(*pgxpool.Pool) { told++ }, nil)
	cust := e.record(typeCustomer, "SFPull Rule", "rule@sfpull.test", "")
	e.sync()
	contact := e.idOf(ObjectContact, cust)
	require.NoError(t, syncrule.Set(e.ctx, e.pool, syncrule.EntityCustomer, syncrule.SourceNone, ""))
	e.org.edit("Contact", contact, map[string]any{"Phone": "555-0333"})
	assert.Zero(t, e.sync().Received)
	assert.Equal(t, "555-0100", e.load(cust).Phone)
	assert.Zero(t, told)

	require.NoError(t, syncrule.Set(e.ctx, e.pool, syncrule.EntityCustomer, syncrule.SourceSalesforce, ""))
	e.org.edit("Contact", contact, map[string]any{"Phone": "555-0334"})
	assert.Equal(t, 1, e.sync().Received)
	assert.Equal(t, "555-0334", e.load(cust).Phone)
	assert.Equal(t, 1, told)
}

func TestSendReadsSalesforceFirstAndRemakesADeletedRecord(t *testing.T) {
	e := newEnv(t)
	lead := e.record(typeLead, "SFPull Send", "send@sfpull.test", "")
	e.sync()
	id := e.idOf(ObjectLead, lead)
	e.org.edit("Lead", id, map[string]any{"City": "Tulsa"})
	res, err := e.svc.SyncRecord(e.ctx, e.pool, lead)
	require.NoError(t, err)
	assert.True(t, res.Received)
	assert.Equal(t, ActionUnchanged, res.Action)
	assert.Equal(t, "Tulsa", e.load(lead).City)

	e.org.mu.Lock()
	delete(e.org.records, "Lead/"+id)
	e.org.mu.Unlock()
	res, err = e.svc.SyncRecord(e.ctx, e.pool, lead)
	require.NoError(t, err)
	assert.Equal(t, ActionCreated, res.Action)
	assert.NotEqual(t, id, res.SFID)
}
