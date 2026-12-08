package controllers

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"stonesuite-backend/docpdf"
	"stonesuite-backend/services"
)

func TestDocumentEmailPayOnline(t *testing.T) {
	const link = "https://buy.stripe.com/test_abc123"
	doc := docpdf.PrintableDoc{Kind: "INVOICE", Number: "INVC-000001", Seller: docpdf.Seller{Name: "Acme Stone"}}

	assert.NotContains(t, linkURLs(documentEmail(doc, "", "a.pdf", 10, docLinks{})), link)
	doc.PayURL = link
	assert.Contains(t, linkURLs(documentEmail(doc, "", "a.pdf", 10, docLinks{})), link)
}

func linkURLs(e *services.Email) []string {
	var out []string
	for _, p := range e.Paragraphs {
		for _, s := range p {
			if s.Href != "" {
				out = append(out, s.Href)
			}
		}
	}
	return out
}
