package main

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/grishalr/courier-social/internal/reports"
)

func TestReportPushBody(t *testing.T) {
	who := func(string) string { return "@me.test" }
	got := reportPushBody(reports.Report{DID: "did:plc:me", Subject: "https://bsky.app/x", Text: "look"}, who)
	if got != "From @me.test\nhttps://bsky.app/x\nlook" {
		t.Fatalf("got %q", got)
	}
	long := reportPushBody(reports.Report{Text: strings.Repeat("é", 2000)}, who)
	if n := utf8.RuneCountInString(long); n != reportPushBodyMax || !strings.HasSuffix(long, "…") {
		t.Fatalf("long body: %d runes", n)
	}
}
