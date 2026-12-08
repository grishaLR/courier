package resolver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTangledPullRepo(t *testing.T) {
	repo := "at://did:plc:owner/sh.tangled.repo/3mcrg2wxh3422"
	for _, c := range []struct {
		record map[string]interface{}
		want   string
	}{
		{map[string]interface{}{"target": map[string]interface{}{"repo": repo, "repoDid": "did:plc:repo"}}, repo},
		{map[string]interface{}{"target": map[string]interface{}{"repo": "did:plc:repo"}}, ""}, // the repo's own DID
		{map[string]interface{}{"repo": repo}, repo},                                           // older records
		{map[string]interface{}{"target": nil}, ""},
	} {
		if got := tangledPullRepo(c.record); got != c.want {
			t.Errorf("%v: %q, want %q", c.record, got, c.want)
		}
	}
}

func TestTangledRepoName(t *testing.T) {
	if got := tangledRepoName(map[string]interface{}{"name": "ocaml-forester"}, "3mjzbu2feiq22"); got != "ocaml-forester" {
		t.Errorf("named: %q", got)
	}
	if got := tangledRepoName(map[string]interface{}{}, "project-pterodactyl"); got != "project-pterodactyl" {
		t.Errorf("older, keyed by name: %q", got)
	}
	if got := tangledRepoName(map[string]interface{}{}, "3mjzbu2feiq22"); got != "" {
		t.Errorf("no name, TID key: %q", got)
	}
}

// Comments read as their own words, from the field each app uses.
func TestCommentText(t *testing.T) {
	r := &Resolver{}
	for collection, record := range map[string]string{
		"sh.tangled.repo.issue.comment": `{"body":"Fixed in 0.2.0","issue":"at://x/sh.tangled.repo.issue/1"}`,
		"sh.tangled.repo.pull.comment":  `{"body":"lgtm!","pull":"at://x/sh.tangled.repo.pull/1"}`,
		"fyi.unravel.frontpage.comment": `{"content":"This was such a good read.","post":{"uri":"at://x/fyi.unravel.frontpage.post/1"}}`,
		"social.arabica.alpha.comment":  `{"text":"test comment","subject":{"uri":"at://x/y/1"}}`,
		"social.grain.comment":          `{"text":"lovely","subject":"at://x/social.grain.photo/1"}`,
		"sh.tangled.feed.comment":       `{"body":"nice catch","subject":{"uri":"at://x/sh.tangled.repo.issue/1"}}`,
		"org.tangled.feed.comment":      `{"body":"merged","subject":{"uri":"at://x/sh.tangled.repo.pull/1"},"replyTo":{"uri":"at://x/org.tangled.feed.comment/1"}}`,
	} {
		var want map[string]interface{}
		_ = json.Unmarshal([]byte(record), &want)
		got := r.RecordText(context.Background(), collection, json.RawMessage(record))
		if got == "" || (got != want["body"] && got != want["content"] && got != want["text"]) {
			t.Errorf("%s: %q", collection, got)
		}
	}
}

// A post starting with blank lines (zeens.app shares) showed as an empty
// preview: apps show one line.
func TestPreviewIsOneLine(t *testing.T) {
	r := &Resolver{}
	got := r.RecordText(context.Background(), "app.bsky.feed.post",
		json.RawMessage(`{"text":"\n\n📷 https://zeens.app/profile/x/post/1\n  second   line"}`))
	if got != "📷 https://zeens.app/profile/x/post/1 second line" {
		t.Fatalf("%q", got)
	}
}

func TestTruncateKeepsCharactersWhole(t *testing.T) {
	s := strings.Repeat("📷", 130)
	got := truncate(s, 120)
	if !utf8.ValidString(got) || []rune(got)[119] != '📷' || !strings.HasSuffix(got, "…") {
		t.Fatalf("%q", got)
	}
}
