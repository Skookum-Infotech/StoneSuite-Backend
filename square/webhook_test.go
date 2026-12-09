package square

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"testing"
)

func sign(url string, body []byte, key string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(url))
	mac.Write(body)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func TestVerifySignature(t *testing.T) {
	body := []byte(`{"type":"payment.updated"}`)
	const url, key = "https://api.example.com/api/webhooks/square/t1", "sig-key"
	cases := []struct {
		name, url, header, key string
		ok                     bool
	}{
		{"valid", url, sign(url, body, key), key, true},
		{"wrong key", url, sign(url, body, "other"), key, false},
		{"wrong url", "https://evil.example/x", sign(url, body, key), key, false},
		{"empty header", url, "", key, false},
		{"empty key", url, sign(url, body, ""), "", false},
	}
	for _, c := range cases {
		err := VerifySignature(body, c.url, c.header, c.key)
		if (err == nil) != c.ok {
			t.Errorf("%s: err=%v want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestParseEvent(t *testing.T) {
	body := []byte(`{"merchant_id":"M","type":"payment.updated","event_id":"e1","data":{"type":"payment","id":"p1",
		"object":{"payment":{"id":"p1","status":"COMPLETED","order_id":"o1","location_id":"L1",
		"amount_money":{"amount":15000,"currency":"USD"},"total_money":{"amount":15000,"currency":"USD"}}}}}`)
	ev, err := ParseEvent(body)
	if err != nil {
		t.Fatal(err)
	}
	if !ev.Paid() || ev.Payment.OrderID != "o1" || ev.Payment.Total().Amount != 15000 {
		t.Fatalf("unexpected event %+v", ev)
	}
	pending, _ := ParseEvent([]byte(`{"type":"payment.updated","data":{"object":{"payment":{"id":"p2","status":"APPROVED"}}}}`))
	if pending.Paid() {
		t.Fatal("an approved but uncompleted payment must not count")
	}
	if _, err := ParseEvent([]byte(`{}`)); err == nil {
		t.Fatal("an event without a type must be rejected")
	}
}
