package controllers

import (
	"fmt"
	"strings"
)

// renderProposed writes the answer for a batch: what was prepared, the
// truncation note, any plan notes and the confirm reminder, as Markdown. Every value is a
// Go-built string from database rows; no model text is included.
func renderProposed(plan proposalPlan, created []proposalItem, total int) string {
	var b strings.Builder
	n := len(created)
	fmt.Fprintf(&b, "I've prepared %d %s for you to review:\n", n, pluralize(plan.noun, n))
	for _, it := range created {
		b.WriteString("\n- " + it.line)
	}
	if n < total {
		fmt.Fprintf(&b, "\n\nShowing the first %d of %d.", n, total)
	}
	for _, note := range plan.notes {
		b.WriteString("\n\n" + note)
	}
	b.WriteString("\n\n" + proposeReviewLine)
	return b.String()
}
