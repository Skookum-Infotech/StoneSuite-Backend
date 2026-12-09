package controllers

import (
	"context"
	"log/slog"
	"strings"

	"stonesuite-backend/docpdf"
	"stonesuite-backend/services"
)

// docLinks are the two places a document-send email can point the customer.
type docLinks struct {
	// Download is the signed, login-free PDF link; "" when none is configured
	// (the PDF is then attached to the email instead).
	Download string
	// Portal is the record's page in the customer portal; "" when the portal
	// has no page for that document type (see portalViewable).
	Portal string
}

// primary is the link the email's button, PDF card and document number use:
// the download when there is one, else the portal page, else none.
func (l docLinks) primary() (url, label string) {
	switch {
	case l.Download != "":
		return l.Download, "Download PDF"
	case l.Portal != "":
		return l.Portal, "View in portal"
	}
	return "", ""
}

// Copy for the sentence after the document number, one per button the email
// ends up with, so the text never promises a button that is not there.
const (
	docSentenceDownload = ". Use the button below to download the PDF."
	docSentencePortal   = ". The PDF is attached; you can also view it in your customer portal with the button below."
	docSentenceAttached = ". The PDF is attached."
)

// documentEmail is the content of a document-send customer email: the seller
// and document number, the attached PDF's card, an optional sender message,
// and one button -- the signed PDF download when there is one, else a portal
// deep-link when the portal can show this document, else no button. It renders
// through the shared template like every other email; the seller's identity
// appears in the text (its logo is on the attached PDF, see
// docpdf.Seller.LogoPNG).
func documentEmail(d docpdf.PrintableDoc, message, fileName string, pdfSize int, links docLinks) *services.Email {
	kind := docKindLabel(d.Kind)
	url, label := links.primary()
	sentence := docSentenceAttached
	switch {
	case links.Download != "":
		sentence = docSentenceDownload
	case links.Portal != "":
		sentence = docSentencePortal
	}
	number := services.Text(d.Number)
	if url != "" {
		number = services.Link(d.Number, url)
	}
	paragraphs := []services.Paragraph{{
		services.Bold(d.Seller.Name), services.Text(" has sent you " + strings.ToLower(kind) + " "),
		number,
		services.Text(sentence),
	}}
	if message != "" {
		paragraphs = append(paragraphs, services.Paragraph{services.Text(message)})
	}
	switch {
	case d.PayURL != "" && d.SquareURL != "":
		// Both providers: the customer chooses how to pay.
		paragraphs = append(paragraphs, services.Paragraph{
			services.Text("Pay this invoice online: "),
			services.Link("pay by card (Stripe)", d.PayURL), services.Text(" or "),
			services.Link("pay with Square", d.SquareURL), services.Text("."),
		})
	case d.PayURL != "" || d.SquareURL != "":
		url := d.PayURL
		if url == "" {
			url = d.SquareURL
		}
		paragraphs = append(paragraphs, services.Paragraph{
			services.Link("Pay this invoice online", url), services.Text("."),
		})
	}
	e := &services.Email{
		Preheader:     kind + " " + d.Number + " from " + d.Seller.Name,
		Badge:         "Document Sent",
		Icon:          services.IconDocArrow,
		Heading:       kind + " " + d.Number,
		HeadingAccent: "is on its way.",
		Subtitle:      "Your document is ready to view.",
		Greet:         true,
		Paragraphs:    paragraphs,
		Attachment:    &services.AttachmentCard{FileName: fileName, Size: services.FormatFileSize(pdfSize)},
		ActionURL:     url,
		ActionLabel:   label,
	}
	return withDownloadLink(e, links.Download)
}

// docKindLabel title-cases a PrintableDoc kind ("SALES ORDER" -> "Sales Order").
func docKindLabel(kind string) string {
	words := strings.Fields(strings.ToLower(kind))
	for i, w := range words {
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ")
}

// sendOwner is the record owner told about a document send: their email,
// control-plane identity id (the id Notify scopes by) and name for the greeting.
type sendOwner struct {
	Email, IdentityID, Name string
}

// notifyOwnerOfSend best-effort-notifies the record's internal owner that
// the document was sent, with the same PDF the customer received attached.
// owner.IdentityID and actorIdentityID are control-plane identity ids (the id
// Notify scopes by), not tenant users.ids. notify is injected (defaults to
// services.SendNotification) so tests don't need a live notify service. A
// failure here is logged and swallowed — the document has already been sent
// and recorded by the time this runs, and a Notify outage must never undo that.
func notifyOwnerOfSend(
	ctx context.Context,
	notify func(context.Context, services.NotificationRequest) error,
	owner sendOwner, tenantID, actorIdentityID string,
	doc docpdf.PrintableDoc, number, workflowKey, recordID string,
	sentTo []string, pdf []byte, fileName string,
) {
	if owner.IdentityID == "" {
		return
	}
	kind := docKindLabel(doc.Kind)
	link := recordLink(workflowKey, recordID)
	sentList := strings.Join(sentTo, ", ")
	err := notify(ctx, services.NotificationRequest{
		TenantID:    tenantID,
		Recipients:  []services.RecipientTarget{{UserID: owner.IdentityID, Email: owner.Email, Name: owner.Name}},
		ActorUserID: actorIdentityID,
		EventType:   "document.sent",
		Resource:    workflowKey,
		ResourceID:  recordID,
		Title:       doc.Kind + " " + number + " sent",
		Body:        "Sent to " + sentList,
		Link:        link,
		Channels:    []string{"email"},
		Email: &services.Email{
			Preheader: kind + " " + number + " was sent to " + sentList + ".",
			Badge:     "Document Sent", Icon: services.IconPlane,
			Heading: kind + " " + number, HeadingAccent: "was sent.",
			Subtitle: "A copy has been shared with your customer.",
			Greet:    true,
			Paragraphs: []services.Paragraph{{services.Text(kind + " " + number + " has been sent to " + sentList +
				". A copy of the PDF is below, and you can open the record anytime to check its status.")}},
			Attachment:  &services.AttachmentCard{FileName: fileName, Size: services.FormatFileSize(len(pdf))},
			ActionURL:   services.AppURL(link),
			ActionLabel: "View " + strings.ToLower(kind),
			Reason:      "you're an account owner.",
		},
		Attachments: []services.NotifyAttachment{
			{FileName: fileName, ContentType: "application/pdf", Content: pdf},
		},
	})
	if err != nil {
		slog.WarnContext(ctx, "documents: notify owner of send failed",
			"record_id", recordID, "error", err)
	}
}

// withDownloadLink points the PDF card, the document-number link and the
// button at url so one click downloads the PDF (the customer portal route is
// not a stable landing page); a blank url leaves the email unchanged.
func withDownloadLink(e *services.Email, url string) *services.Email {
	if url == "" {
		return e
	}
	if e.Attachment != nil {
		e.Attachment.URL = url
	}
	e.ActionURL, e.ActionLabel = url, "Download PDF"
	for _, p := range e.Paragraphs {
		for i := range p {
			if p[i].Href != "" {
				p[i].Href = url
			}
		}
	}
	return e
}
