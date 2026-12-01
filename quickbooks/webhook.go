package quickbooks

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrBadSignature means the request did not come from Intuit: the HMAC over the
// raw body did not match the intuit-signature header.
var ErrBadSignature = errors.New("quickbooks: webhook signature does not match")

// SignatureHeader is the header Intuit signs a webhook with.
const SignatureHeader = "intuit-signature"

// MaxWebhookBodyBytes caps a webhook body. Intuit batches a company's changes, but
// one notification stays well inside this.
const MaxWebhookBodyBytes = 1 << 20

// VerifyWebhookSignature checks Intuit's signature over the raw request body.
// Intuit sends the base64 of HMAC-SHA256(body, verifier token); nothing else is
// signed, so the body bytes must be the ones received, never re-marshalled JSON.
// There is no timestamp in the signature, so this proves origin, not freshness.
func VerifyWebhookSignature(verifierToken string, body []byte, header string) error {
	if verifierToken == "" {
		return ErrNotConfigured
	}
	want, err := base64.StdEncoding.DecodeString(strings.TrimSpace(header))
	if err != nil || len(want) == 0 {
		return ErrBadSignature
	}
	mac := hmac.New(sha256.New, []byte(verifierToken))
	mac.Write(body)
	if !hmac.Equal(want, mac.Sum(nil)) {
		return ErrBadSignature
	}
	return nil
}

// WebhookEvent is one changed QuickBooks record, as the webhook reports it.
type WebhookEvent struct {
	RealmID string
	// EntityType is StoneSuite's own entity type (EntityInvoice, ...), already
	// translated from Intuit's name.
	EntityType  string
	QBOID       string
	Operation   string
	LastUpdated time.Time
}

// intuitEntities maps the names Intuit uses in a notification to StoneSuite's
// entity types. A name that is missing here is an entity this integration does
// not sync, and its events are dropped.
var intuitEntities = map[string]string{
	"Customer":      EntityCustomer,
	"Item":          EntityItem,
	"Invoice":       EntityInvoice,
	"Payment":       EntityPayment,
	"CreditMemo":    EntityCreditMemo,
	"RefundReceipt": EntityRefund,
}

// webhookPayload is Intuit's notification body.
type webhookPayload struct {
	EventNotifications []struct {
		RealmID         string `json:"realmId"`
		DataChangeEvent struct {
			Entities []struct {
				Name        string `json:"name"`
				ID          string `json:"id"`
				Operation   string `json:"operation"`
				LastUpdated string `json:"lastUpdated"`
			} `json:"entities"`
		} `json:"dataChangeEvent"`
	} `json:"eventNotifications"`
}

// syncOrder is the order events are applied in, matching AutoSync: a record is only
// usable once the records it points at are linked, so an invoice's customer and items
// go first, and the payments and credits that settle it go after.
var syncOrder = map[string]int{
	EntityCustomer:   0,
	EntityItem:       1,
	EntityInvoice:    2,
	EntityPayment:    3,
	EntityCreditMemo: 4,
	EntityRefund:     5,
}

// ParseWebhook reads a verified notification body into the events this integration
// syncs, in the order they must be applied. Entities StoneSuite does not sync, and
// events with no id, are left out; a body with none of interest yields no events and
// no error, which the caller acknowledges like any other.
func ParseWebhook(body []byte) ([]WebhookEvent, error) {
	var p webhookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("quickbooks: decode webhook body: %w", err)
	}
	var out []WebhookEvent
	for _, n := range p.EventNotifications {
		if n.RealmID == "" {
			continue
		}
		for _, e := range n.DataChangeEvent.Entities {
			entityType, ok := intuitEntities[e.Name]
			if !ok || e.ID == "" {
				continue
			}
			ev := WebhookEvent{
				RealmID: n.RealmID, EntityType: entityType,
				QBOID: e.ID, Operation: e.Operation,
			}
			// Intuit sends an ISO-8601 time; an unparsable one is not worth
			// dropping the event for, since only the pull's own data is used.
			if t, err := time.Parse(time.RFC3339, e.LastUpdated); err == nil {
				ev.LastUpdated = t
			}
			out = append(out, ev)
		}
	}
	SortWebhookEvents(out)
	return out, nil
}

// SortWebhookEvents puts events into syncOrder, oldest edit first within an entity.
func SortWebhookEvents(events []WebhookEvent) {
	// A small, almost-sorted slice: insertion sort keeps it allocation-free and
	// stable without pulling in a comparator closure.
	for i := 1; i < len(events); i++ {
		for j := i; j > 0 && webhookLess(events[j], events[j-1]); j-- {
			events[j], events[j-1] = events[j-1], events[j]
		}
	}
}

func webhookLess(a, b WebhookEvent) bool {
	if syncOrder[a.EntityType] != syncOrder[b.EntityType] {
		return syncOrder[a.EntityType] < syncOrder[b.EntityType]
	}
	return a.LastUpdated.Before(b.LastUpdated)
}
