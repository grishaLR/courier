package spacedust

import (
	"testing"

	"github.com/grishalr/courier-social/internal/classifier"
)

func classify(source, subject string) *classifier.Notification {
	return ClassifyLink(&Event{Link: Link{Source: source, SourceRecord: "at://did:plc:them/" + source[:indexColon(source)] + "/3n43jaxvwls2e", Subject: subject}})
}

func indexColon(s string) int {
	for i := range s {
		if s[i] == ':' {
			return i
		}
	}
	return len(s)
}

// Each app's links read as what they are, whichever stream brought them.
func TestOtherAppsLinks(t *testing.T) {
	for source, want := range map[string]classifier.NotificationType{
		"social.grain.favorite:subject":                       classifier.Favorite,
		"social.grain.comment:subject":                        classifier.Reply,
		"social.arabica.alpha.like:subject.uri":               classifier.Like,
		"social.arabica.alpha.comment:subject.uri":            classifier.Reply,
		"sh.tangled.feed.star:subject":                        classifier.Star,
		"sh.tangled.feed.reaction:subject":                    classifier.Reaction,
		"sh.tangled.repo.issue.comment:issue":                 classifier.Reply,
		"sh.tangled.repo.pull.comment:pull":                   classifier.Reply,
		"sh.tangled.graph.follow:subject":                     classifier.Follow,
		"sh.tangled.feed.comment:subject.uri":                 classifier.Reply,
		"sh.tangled.feed.comment:replyTo.uri":                 classifier.Reply,
		"sh.tangled.repo.collaborator:subject":                classifier.Invite,
		"social.grain.graph.follow:subject":                   classifier.Follow,
		"social.arabica.alpha.comment:parent.uri":             classifier.Reply,
		"community.lexicon.calendar.unspecced.invite:invitee": classifier.Invite,
		"org.tangled.feed.comment:subject.uri":                classifier.Reply,
		"fyi.unravel.frontpage.vote:subject.uri":              classifier.Like,
		"fyi.unravel.frontpage.comment:post.uri":              classifier.Reply,
		"fyi.unravel.frontpage.comment:parent.uri":            classifier.Reply,
		"community.lexicon.calendar.rsvp:subject.uri":         classifier.RSVP,
		"events.smokesignal.calendar.rsvp:subject.uri":        classifier.RSVP,
		"app.bsky.feed.post:facets.features.did":              classifier.Mention,
		"app.bsky.feed.post:reply.parent.uri":                 classifier.Reply,
		"app.bsky.feed.post:embed.record.uri":                 classifier.Quote,
		"app.bsky.feed.post:embed.record.record.uri":          classifier.Quote,
	} {
		if got := classify(source, "at://did:plc:me/x.y.z/1").Type; got != want {
			t.Errorf("%s: %s, want %s", source, got, want)
		}
	}
}

// A link is typed by the catalog's kind for its source, as on Jetstream.
func TestLinksTypedByKinds(t *testing.T) {
	classifier.SetKinds(map[string]string{
		"blog.pckt.mini.post:reply.parent.uri": "reply",
		"blog.pckt.mini.post:subject":          "comment",
	})
	t.Cleanup(func() { classifier.SetKinds(nil) })
	for source, want := range map[string]classifier.NotificationType{
		"blog.pckt.mini.post:reply.parent.uri": classifier.Reply,
		"blog.pckt.mini.post:subject":          classifier.Comment,
		"blog.pckt.mini.follow:subject":        classifier.Follow,
	} {
		if n := classify(source, "did:plc:me"); n.Type != want || n.Source != source {
			t.Errorf("%s: %s, want %s", source, n.Type, want)
		}
	}
}
