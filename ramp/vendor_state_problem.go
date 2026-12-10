package ramp

import "context"

// noVendorStateProblem is put on a bill whose Ramp vendor has no state. Ramp reads
// US states only, so a vendor outside the US (or with no state here) reaches Ramp
// without one, and Ramp asks for it before the bill can be paid.
const noVendorStateProblem = "Ramp needs the vendor's US state before it can pay this bill, and this vendor has none here (Ramp only takes US states). Add the state to the vendor in Ramp"

// vendorStateProblem is noVendorStateProblem when neither StoneSuite nor Ramp has a
// US state for the vendor, else "". Ramp is only asked when StoneSuite has none.
func (a *api) vendorStateProblem(ctx context.Context, vendorUUID, rampVendorID string) (string, error) {
	ours, err := vendorState(ctx, a.pool, vendorUUID)
	if err != nil || ours != "" || rampVendorID == "" {
		return "", err
	}
	rv, err := a.vendor(ctx, rampVendorID)
	if err != nil {
		if notFound(err) {
			return "", nil
		}
		return "", err
	}
	if rv.State != "" {
		return "", nil
	}
	return noVendorStateProblem, nil
}
