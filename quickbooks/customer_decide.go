package quickbooks

import "time"

// action is what one customer pair needs.
type action int

const (
	actNone   action = iota // already in step
	actRecord               // both sides already agree; just remember the link
	actPush                 // StoneSuite -> QuickBooks
	actPull                 // QuickBooks -> StoneSuite
)

// decideInput describes one StoneSuite/QuickBooks customer pair.
//
// Stored is the fingerprint saved at the last sync ("" for a pair never synced,
// which counts as both sides having changed). A side "changed" when its current
// fingerprint differs from Stored; comparing fingerprints, not timestamps,
// keeps our own writes from looking like edits and bouncing back.
type decideInput struct {
	LocalHash, QBOHash, Stored string
	LocalAt, QBOAt             time.Time
}

// decide applies "last edit wins". Only one side changed: copy it across. Both
// changed to different things: the newer edit wins, and StoneSuite on a tie.
func decide(in decideInput) action {
	localChanged := in.LocalHash != in.Stored
	qboChanged := in.QBOHash != in.Stored
	switch {
	case !localChanged && !qboChanged:
		return actNone
	case in.LocalHash == in.QBOHash:
		return actRecord
	case localChanged && !qboChanged:
		return actPush
	case qboChanged && !localChanged:
		return actPull
	case in.QBOAt.After(in.LocalAt):
		return actPull
	default:
		return actPush
	}
}

// withoutPull applies the customer sync rule when QuickBooks may not change
// StoneSuite customers (syncrule): StoneSuite then owns the customer. A pull
// becomes a push when StoneSuite changed too, and otherwise nothing, so an edit
// made only in QuickBooks stays there until StoneSuite's next change overwrites it.
func withoutPull(a action, in decideInput) action {
	if a != actPull {
		return a
	}
	if in.LocalHash != in.Stored {
		return actPush
	}
	return actNone
}
