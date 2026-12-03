package controllers

import (
	"fmt"
	"strings"
)

// renderProposed writes the answer for a batch: what was prepared, the
// truncation note, any plan notes and the pointer to Actions. Every value is a
// Go-built string from database rows; no model text is included.
func renderProposed(plan proposalPlan, created []proposalItem, total int) string {
	var b strings.Builder
	n := len(created)
	fmt.Fprintf(&b, "I've prepared %d %s for you to review:", n, pluralize(plan.noun, n))
	for _, it := range created {
		b.WriteString("\n• " + it.line)
	}
	if n < total {
		fmt.Fprintf(&b, "\nShowing the first %d of %d.", n, total)
	}
	for _, note := range plan.notes {
		b.WriteString("\n" + note)
	}
	b.WriteString("\n" + proposeReviewLine)
	return b.String()
}
