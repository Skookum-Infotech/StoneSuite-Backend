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

// draftProblem is the problem a StoneSuite draft still waiting in Ramp should show:
// noVendorStateProblem while its vendor has no US state, else "". ok is false when
// that could not be checked, so a failed lookup neither flags nor clears the bill.
func (a *api) draftProblem(ctx context.Context, vendorUUID string) (problem string, ok bool) {
	rampVendorID, err := vendorLink(ctx, a.pool, "local_id", "ramp_id", vendorUUID)
	if err != nil {
		return "", false
	}
	problem, err = a.vendorStateProblem(ctx, vendorUUID, rampVendorID)
	return problem, err == nil
}
