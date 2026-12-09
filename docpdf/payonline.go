package docpdf

import "github.com/go-pdf/fpdf"

const (
	payOnlineText = "Pay this invoice online"
	payOnlineH    = 10.0
	payOnlinePt   = 10.0

	payStripeText = "Pay with card (Stripe)"
	paySquareText = "Pay with Square"
)

// payBand is one clickable "pay online" band.
type payBand struct{ label, url string }

// payBands lists the bands to draw: one per provider with a link. With two providers
// each band names its provider so the payer can choose; with one the band is generic.
func payBands(d PrintableDoc) []payBand {
	switch {
	case d.PayURL != "" && d.SquareURL != "":
		return []payBand{{payStripeText, d.PayURL}, {paySquareText, d.SquareURL}}
	case d.PayURL != "":
		return []payBand{{payOnlineText, d.PayURL}}
	case d.SquareURL != "":
		return []payBand{{payOnlineText, d.SquareURL}}
	}
	return nil
}

// payOnlineReserve is the height drawPayOnline needs, or 0 when it draws nothing.
func payOnlineReserve(d PrintableDoc) float64 {
	return float64(len(payBands(d))) * (sectionGap + payOnlineH)
}

// drawPayOnline draws a clickable band per payment provider linking to its online
// payment page, sectionGap below the cursor, and leaves the cursor at the last band's
// bottom edge.
func drawPayOnline(pdf *fpdf.Fpdf, d PrintableDoc) {
	for _, b := range payBands(d) {
		top := sectionTop(pdf, payOnlineH)
		setFill(pdf, colTint)
		pdf.RoundedRect(marginX, top, contentW, payOnlineH, paymentRadius, "1234", "F")
		pdf.SetFont(fontFace, "BU", payOnlinePt)
		setText(pdf, colInk)
		pdf.SetXY(marginX, top)
		pdf.CellFormat(contentW, payOnlineH, b.label, "", 0, "C", false, 0, b.url)
		pdf.SetY(top + payOnlineH)
	}
}
