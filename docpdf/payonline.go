package docpdf

import "github.com/go-pdf/fpdf"

const (
	payOnlineText = "Pay this invoice online"
	payOnlineH    = 10.0
	payOnlinePt   = 10.0
)

// payOnlineReserve is the height drawPayOnline needs, or 0 when it draws nothing.
func payOnlineReserve(d PrintableDoc) float64 {
	if d.PayURL == "" {
		return 0
	}
	return sectionGap + payOnlineH
}

// drawPayOnline draws a clickable band linking to the online payment page, sectionGap
// below the cursor, and leaves the cursor at its bottom edge.
func drawPayOnline(pdf *fpdf.Fpdf, d PrintableDoc) {
	if d.PayURL == "" {
		return
	}
	top := sectionTop(pdf, payOnlineH)
	setFill(pdf, colTint)
	pdf.RoundedRect(marginX, top, contentW, payOnlineH, paymentRadius, "1234", "F")
	pdf.SetFont(fontFace, "BU", payOnlinePt)
	setText(pdf, colInk)
	pdf.SetXY(marginX, top)
	pdf.CellFormat(contentW, payOnlineH, payOnlineText, "", 0, "C", false, 0, d.PayURL)
	pdf.SetY(top + payOnlineH)
}
