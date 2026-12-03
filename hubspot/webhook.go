package hubspot

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// SignatureHeader carries the base64 HMAC-SHA256 of a notification.
	SignatureHeader = "X-HubSpot-Signature-v3"
	// TimestampHeader carries when HubSpot signed it, in epoch milliseconds.
	TimestampHeader = "X-HubSpot-Request-Timestamp"
	// MaxWebhookBodyBytes caps one notification; HubSpot sends at most 100 events.
	MaxWebhookBodyBytes = 1 << 20
	// maxSignatureAge rejects a replayed notification, per HubSpot's own rule.
	maxSignatureAge = 5 * time.Minute

	// contactTypeID is HubSpot's object type id for contacts, which its newer
	// "object.*" events carry instead of naming the type.
	contactTypeID = "0-1"
)

// ErrBadSignature means a notification was not signed by our HubSpot app, or is too old.
var ErrBadSignature = errors.New("hubspot: invalid webhook signature")

// WebhookEvent is one contact HubSpot says changed.
type WebhookEvent struct {
	HubID string
	HSID  string
	// MergedInto is the surviving contact's id when this one was merged away.
	MergedInto string
}

// WebhookEnabled reports whether notifications can be verified at all.
func (s *Service) WebhookEnabled() bool { return s.client.cfg.Configured() }

// VerifyWebhook checks HubSpot's v3 signature: HMAC-SHA256 with the app's client
// secret over method + URL + raw body + timestamp. The URL is the one HubSpot
// called, which this server can only infer behind a proxy, so each candidate is
// tried; a caller who cannot compute the HMAC gains nothing from that.
func (s *Service) VerifyWebhook(method string, urls []string, body []byte, timestamp, signature string) error {
	secret := s.client.cfg.ClientSecret
	if secret == "" || signature == "" {
		return ErrBadSignature
	}
	ms, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return ErrBadSignature
	}
	if age := s.now().Sub(time.UnixMilli(ms)); age > maxSignatureAge || age < -maxSignatureAge {
		return ErrBadSignature
	}
	got, err := base64.StdEncoding.DecodeString(signature)
	if err != nil {
		return ErrBadSignature
	}
	for _, u := range urls {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(method + u))
		mac.Write(body)
		mac.Write([]byte(timestamp))
		if hmac.Equal(mac.Sum(nil), got) {
			return nil
		}
	}
	return ErrBadSignature
}

// rawEvent is one entry of HubSpot's notification array.
type rawEvent struct {
	PortalID         json.Number   `json:"portalId"`
	ObjectID         json.Number   `json:"objectId"`
	ObjectTypeID     string        `json:"objectTypeId"`
	SubscriptionType string        `json:"subscriptionType"`
	PrimaryObjectID  json.Number   `json:"primaryObjectId"`
	MergedObjectIDs  []json.Number `json:"mergedObjectIds"`
	NewObjectID      json.Number   `json:"newObjectId"`
}

func (e rawEvent) isContact() bool {
	return strings.HasPrefix(e.SubscriptionType, "contact.") ||
		(strings.HasPrefix(e.SubscriptionType, "object.") && e.ObjectTypeID == contactTypeID)
}

// idOf is an id as text, or "" when HubSpot sent none (it may send 0).
func idOf(n json.Number) string {
	if n.String() == "0" {
		return ""
	}
	return n.String()
}

// ParseWebhook reads a verified notification into the contacts it concerns, one
// event per contact however many of its properties changed. Property values in the
// payload are ignored: events arrive out of order, so the contact is read fresh.
func ParseWebhook(body []byte) ([]WebhookEvent, error) {
	var raw []rawEvent
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("hubspot: decode webhook: %w", err)
	}
	var out []WebhookEvent
	at := map[string]int{}
	add := func(e WebhookEvent) {
		if e.HubID == "" || e.HSID == "" || e.HSID == e.MergedInto {
			return
		}
		key := e.HubID + "/" + e.HSID
		i, seen := at[key]
		if !seen {
			at[key] = len(out)
			out = append(out, e)
			return
		}
		if e.MergedInto != "" {
			out[i].MergedInto = e.MergedInto
		}
	}
	for _, e := range raw {
		if !e.isContact() {
			continue
		}
		hub := idOf(e.PortalID)
		if !strings.HasSuffix(e.SubscriptionType, ".merge") {
			add(WebhookEvent{HubID: hub, HSID: idOf(e.ObjectID)})
			continue
		}
		// A merge may keep the primary contact's id or give the result a new one.
		survivor := idOf(e.NewObjectID)
		if survivor == "" {
			survivor = idOf(e.PrimaryObjectID)
		}
		if survivor == "" {
			continue
		}
		for _, id := range append([]json.Number{e.PrimaryObjectID}, e.MergedObjectIDs...) {
			add(WebhookEvent{HubID: hub, HSID: idOf(id), MergedInto: survivor})
		}
		add(WebhookEvent{HubID: hub, HSID: survivor})
	}
	return out, nil
}
