package controllers

import (
	"fmt"
	"strconv"
	"strings"

	ragcore "github.com/Skookum-Infotech/go-rag/rag"

	"stonesuite-backend/ai"
	"stonesuite-backend/airouter"
	"stonesuite-backend/globalsearch"
)

const (
	// routerListMaxRows is how many rows a list answer shows.
	routerListMaxRows = 10
	// routerDateLayout formats dates in answers.
	routerDateLayout = "2006-01-02"
	// routerThousandsGroup is the digit group size of a formatted amount.
	routerThousandsGroup = 3
	routerRowSeparator   = " — "
)

// formatUSD renders v as "$1,234.50" ("-$5.00" for a negative).
func formatUSD(v float64) string {
	sign := ""
	if v < 0 {
		sign, v = "-", -v
	}
	whole, frac, _ := strings.Cut(strconv.FormatFloat(v, 'f', 2, 64), ".")
	var b strings.Builder
	for i, c := range whole {
		if i > 0 && (len(whole)-i)%routerThousandsGroup == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return sign + "$" + b.String() + "." + frac
}

// describeRouterFilter states the applied filters, e.g. "with status sent, for
// customer Acme, created 2026-10-01 to 2026-10-31". partyName is the resolved
// customer or vendor display name.
func describeRouterFilter(s airouter.Slots, unpaid bool, dateField, partyName string) string {
	var parts []string
	if s.Status == airouter.StatusOpen {
		parts = append(parts, "that are open")
	} else if s.Status != "" {
		parts = append(parts, "with status "+strings.ReplaceAll(s.Status, "_", " "))
	}
	if s.Overdue {
		parts = append(parts, "that are overdue")
	} else if unpaid && s.Status != airouter.StatusOpen {
		parts = append(parts, "that are unpaid")
	}
	if partyName != "" {
		noun := "customer"
		if s.RecordType == routerTypePurchaseOrder {
			noun = "vendor"
		}
		parts = append(parts, "for "+noun+" "+cleanEntityName(partyName))
	}
	switch {
	case s.AmountMin != nil && s.AmountMax != nil:
		parts = append(parts, "with a total between "+formatUSD(*s.AmountMin)+" and "+formatUSD(*s.AmountMax))
	case s.AmountMin != nil:
		parts = append(parts, "with a total of at least "+formatUSD(*s.AmountMin))
	case s.AmountMax != nil:
		parts = append(parts, "with a total of at most "+formatUSD(*s.AmountMax))
	}
	if date := describeRouterDates(s, dateField); date != "" {
		parts = append(parts, date)
	}
	return strings.Join(parts, ", ")
}

// describeRouterDates renders the date range with its field, or "".
func describeRouterDates(s airouter.Slots, dateField string) string {
	verb := "created"
	if dateField == globalsearch.AIFilterDateDue {
		verb = "due"
	}
	switch {
	case s.DateFrom != nil && s.DateTo != nil:
		return fmt.Sprintf("%s %s to %s", verb, s.DateFrom.Format(routerDateLayout), s.DateTo.Format(routerDateLayout))
	case s.DateFrom != nil:
		return verb + " since " + s.DateFrom.Format(routerDateLayout)
	case s.DateTo != nil:
		return verb + " through " + s.DateTo.Format(routerDateLayout)
	}
	return ""
}

// renderRouterAnswer writes the count, sum or list answer. useBalance totals
// the outstanding balance instead of the grand total (unpaid and overdue invoices).
func renderRouterAnswer(template, label, desc string, useBalance bool, rows []globalsearch.AIFilterRow, more bool) ragcore.AskResult {
	suffix := ""
	if desc != "" {
		suffix = " " + desc
	}
	res := ragcore.AskResult{Citations: []ragcore.Citation{}}
	n := len(rows)
	switch template {
	case airouter.TmplCountRecords:
		res.Answer = fmt.Sprintf("You have %s %s%s.", countPhrase(n, more), pluralize(label, countNoun(n, more)), suffix)
	case airouter.TmplSumAmount:
		res.Answer = renderRouterSum(label, suffix, useBalance, rows, more)
	default:
		res.Answer, res.Citations = renderRouterList(label, suffix, useBalance, rows, more)
	}
	return res
}

// countPhrase is "N", or "more than N" when the row cap was hit.
func countPhrase(n int, more bool) string {
	if more {
		return fmt.Sprintf("more than %d", n)
	}
	return strconv.Itoa(n)
}

// countNoun is the number that decides a noun's plural form.
func countNoun(n int, more bool) int {
	if more {
		return n + 1
	}
	return n
}

// renderRouterSum totals the rows; past the cap it declines rather than give a wrong total.
func renderRouterSum(label, suffix string, useBalance bool, rows []globalsearch.AIFilterRow, more bool) string {
	n := len(rows)
	if more {
		return fmt.Sprintf("More than %d %s match%s, so I can't total them reliably. Try narrowing by status or date.", n, pluralize(label, n+1), suffix)
	}
	if n == 0 {
		return fmt.Sprintf("No %s found%s.", pluralize(label, 0), suffix)
	}
	var total float64
	for _, r := range rows {
		if useBalance {
			total += r.Balance
		} else {
			total += r.Total
		}
	}
	what := "Total"
	if useBalance {
		what = "Total outstanding balance"
	}
	return fmt.Sprintf("%s %s across %d %s%s.", what, formatUSD(total), n, pluralize(label, n), suffix)
}

// renderRouterList writes a summary line plus up to routerListMaxRows rows,
// with one citation per listed row. The chat renders answers as Markdown, so
// rows are list items and a blank line ends the list.
func renderRouterList(label, suffix string, useBalance bool, rows []globalsearch.AIFilterRow, more bool) (string, []ragcore.Citation) {
	n := len(rows)
	if n == 0 {
		return fmt.Sprintf("No %s found%s.", pluralize(label, 0), suffix), []ragcore.Citation{}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Found %s %s%s:\n", countPhrase(n, more), pluralize(label, countNoun(n, more)), suffix)
	shown := rows
	if len(shown) > routerListMaxRows {
		shown = shown[:routerListMaxRows]
	}
	cites := make([]ragcore.Citation, 0, len(shown))
	for _, r := range shown {
		amount := formatUSD(r.Total)
		if useBalance {
			amount = formatUSD(r.Balance) + " due"
		}
		b.WriteString("\n- " + strings.Join([]string{r.Number, r.Party, r.StatusCode, amount, r.Date.Format(routerDateLayout)}, routerRowSeparator))
		cites = append(cites, ragcore.Citation{SourceType: ai.CorpusRecords, SourceID: r.ID, Snippet: r.Number})
	}
	if rest := n - len(shown); rest > 0 {
		plus := ""
		if more {
			plus = "+"
		}
		fmt.Fprintf(&b, "\n\n…and %d%s more.", rest, plus)
	}
	return b.String(), cites
}
