package main

import (
	"strings"
	"unicode/utf8"

	"github.com/grishalr/courier-social/internal/reports"
)

// reportPushBodyMax keeps a report's push well under the push services'
// payload limits; the whole report stays in Redis (report:<id>).
const reportPushBodyMax = 600

// reportPushBody is what an admin's push says about a report: who sent it,
// what it points to, and what they wrote.
func reportPushBody(rep reports.Report, who func(did string) string) string {
	var b strings.Builder
	b.WriteString("From " + who(rep.DID))
	if rep.Subject != "" {
		b.WriteString("\n" + rep.Subject)
	}
	if rep.Text != "" {
		b.WriteString("\n" + rep.Text)
	}
	s := b.String()
	if utf8.RuneCountInString(s) > reportPushBodyMax {
		s = string([]rune(s)[:reportPushBodyMax-1]) + "…"
	}
	return s
}
