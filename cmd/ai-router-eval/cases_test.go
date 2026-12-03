package main

import (
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCasesValidation(t *testing.T) {
	const ok = `{"id":"x1","category":"count_records","question":"how many invoices","expect":{"template":"count_records","slots":{"record_type":"invoice"}}}`
	tests := []struct {
		name    string
		json    string
		wantErr string // substring; empty = valid
	}{
		{"valid", `[` + ok + `]`, ""},
		{"duplicate id", `[` + ok + `,` + ok + `]`, `case "x1": duplicate id`},
		{"unknown template", `[{"id":"t1","category":"help","question":"q","expect":{"template":"nope","slots":{}}}]`, `case "t1": unknown template`},
		{"unknown slot", `[{"id":"s1","category":"count_records","question":"q","expect":{"template":"count_records","slots":{"colour":"red"}}}]`, `case "s1": slot "colour" not allowed`},
		{"slot not allowed for template", `[{"id":"s2","category":"help","question":"q","expect":{"template":"help","slots":{"status":"draft"}}}]`, `case "s2": slot "status" not allowed`},
		{"bad enum value", `[{"id":"e1","category":"count_records","question":"q","expect":{"template":"count_records","slots":{"record_type":"widget"}}}]`, `case "e1": expected slots invalid`},
		{"bad date format", `[{"id":"d1","category":"list_records","question":"q","expect":{"template":"list_records","slots":{"date_from":"11/01/2026"}}}]`, `case "d1": expected slots invalid`},
		{"date_field without range", `[{"id":"d2","category":"list_records","question":"q","expect":{"template":"list_records","slots":{"date_field":"due"}}}]`, `case "d2"`},
		{"dates reversed", `[{"id":"d3","category":"list_records","question":"q","expect":{"template":"list_records","slots":{"date_from":"2026-11-02","date_to":"2026-11-01"}}}]`, `case "d3"`},
		{"wrong value type", `[{"id":"v1","category":"list_records","question":"q","expect":{"template":"list_records","slots":{"amount_min":"5k"}}}]`, `case "v1": expected slots invalid`},
		{"fractional days", `[{"id":"v2","category":"followup_stale_quotes","question":"q","expect":{"template":"followup_stale_quotes","slots":{"days":1.5}}}]`, `case "v2": expected slots invalid`},
		{"unknown category", `[{"id":"c1","category":"misc","question":"q","expect":{"template":"help","slots":{}}}]`, `case "c1": unknown category`},
		{"category mismatch", `[{"id":"c2","category":"help","question":"q","expect":{"template":"unsupported","slots":{}}}]`, `case "c2"`},
		{"follow_up needs history", `[{"id":"f1","category":"follow_up","question":"and Acme?","expect":{"template":"help","slots":{}}}]`, `case "f1": follow_up case has no history`},
		{"follow_up with history", `[{"id":"f2","category":"follow_up","question":"and Acme?","history":[{"role":"user","content":"a"},{"role":"assistant","content":"b"}],"expect":{"template":"customer_brief","slots":{"customer_name":"Acme"}}}]`, ""},
		{"bad history role", `[{"id":"h1","category":"follow_up","question":"q","history":[{"role":"system","content":"a"}],"expect":{"template":"help","slots":{}}}]`, `case "h1"`},
		{"empty question", `[{"id":"q1","category":"help","question":" ","expect":{"template":"help","slots":{}}}]`, `case "q1": empty question`},
		{"unknown field", `[{"id":"u1","category":"help","question":"q","expect":{"template":"help","slots":{}},"note":"x"}]`, `unknown field`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseCases([]byte(tc.json))
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// TestCasesFile validates the real case files when they exist.
func TestCasesFile(t *testing.T) {
	for _, path := range []string{"cases.json", "cases_holdout.json"} {
		t.Run(path, func(t *testing.T) {
			if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
				t.Skipf("%s not present", path)
			}
			cases, err := loadCases(path)
			require.NoError(t, err)
			assert.NotEmpty(t, cases)
		})
	}
}
