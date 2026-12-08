package main

import (
	"testing"

	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/spacedust"
)

// A Spacedust star on a repo's own DID reaches the repo's owner, about the
// repo; links to a watched user are left alone; unknown DIDs too.
func TestRouteToOwner(t *testing.T) {
	const alice, repo, repoRec = "did:plc:alice", "did:plc:repo", "at://did:plc:alice/sh.tangled.repo/courier"
	route := func(did string) (string, string, bool) {
		switch did {
		case alice:
			return alice, "", true
		case repo:
			return alice, repoRec, true
		}
		return "", "", false
	}
	star := spacedust.ClassifyLink(&spacedust.Event{Kind: "link", Link: spacedust.Link{
		Operation: "create", Source: "sh.tangled.feed.star:subject.did",
		SourceRecord: "at://did:plc:bob/sh.tangled.feed.star/1", Subject: repo,
	}})
	routeToOwner(star, route)
	if star.ForDID != alice || star.SubjectURI != repoRec {
		t.Fatalf("%+v", star)
	}

	// A pull naming the repo by DID, alongside its at-uri subject elsewhere.
	n := &classifier.Notification{ForDID: repo, SubjectURI: "at://did:plc:alice/sh.tangled.repo/x"}
	routeToOwner(n, route)
	if n.ForDID != alice || n.SubjectURI != "at://did:plc:alice/sh.tangled.repo/x" {
		t.Fatalf("%+v", n)
	}

	for _, d := range []string{alice, "did:plc:nobody"} {
		n := &classifier.Notification{ForDID: d, SubjectURI: d}
		routeToOwner(n, route)
		if n.ForDID != d || n.SubjectURI != d {
			t.Fatalf("%s: %+v", d, n)
		}
	}
}
