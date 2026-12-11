package classifier

import "testing"

func withKinds(t *testing.T, m map[string]string) {
	t.Helper()
	SetKinds(m)
	t.Cleanup(func() { SetKinds(nil) })
}

// One collection can make different notifications by where it points: a
// pckt note is a reply at reply.parent.uri and a comment at subject; a
// Leaflet post naming someone in its text mentions them. Records in the
// shapes the apps write (pckt's from a real note, Leaflet's a real post's
// blocks).
func TestKindsTypeBySourcePath(t *testing.T) {
	withSources(t,
		"blog.pckt.mini.post:reply.parent.uri",
		"blog.pckt.mini.post:subject",
		"pub.leaflet.comment:reply.parent",
		"pub.leaflet.comment:subject",
		"pub.leaflet.document:pages.blocks.block.facets.features.did",
		"pub.leaflet.document:pages.blocks.block.children.content.facets.features.did",
	)
	withKinds(t, map[string]string{
		"blog.pckt.mini.post:reply.parent.uri":                                         "reply",
		"blog.pckt.mini.post:subject":                                                  "comment",
		"pub.leaflet.comment:reply.parent":                                             "reply",
		"pub.leaflet.comment:subject":                                                  "comment",
		"pub.leaflet.document:pages.blocks.block.facets.features.did":                  "mention",
		"pub.leaflet.document:pages.blocks.block.children.content.facets.features.did": "mention",
	})
	doc := "at://" + alice + "/site.standard.document/3mjsqktsvjt2d"
	note := "at://" + alice + "/blog.pckt.mini.post/3mx4ga46abnvp"
	leafletDoc := "at://" + alice + "/pub.leaflet.document/3mabsropbo22q"
	aliceComment := "at://" + alice + "/pub.leaflet.comment/3mbdbw3ltlk2y"
	for _, tc := range []struct {
		name, collection, record string
		typ                      NotificationType
		subject, source          string
	}{
		{"pckt comment", "blog.pckt.mini.post",
			`{"$type":"blog.pckt.mini.post","createdAt":"2026-10-05T07:44:09.586Z","langs":["en"],"subject":"` + doc + `","text":"check out one of those keyboard phones"}`,
			Comment, doc, "blog.pckt.mini.post:subject"},
		{"pckt reply", "blog.pckt.mini.post",
			`{"$type":"blog.pckt.mini.post","createdAt":"2026-10-05T07:44:09.586Z","reply":{"root":{"uri":"` + note + `","cid":"bafy"},"parent":{"uri":"` + note + `","cid":"bafy"}},"text":"agreed"}`,
			Reply, note, "blog.pckt.mini.post:reply.parent.uri"},
		{"leaflet comment", "pub.leaflet.comment",
			`{"$type":"pub.leaflet.comment","createdAt":"2026-01-01T02:01:20.830Z","plaintext":"Awesome!!","subject":"` + leafletDoc + `"}`,
			Comment, leafletDoc, "pub.leaflet.comment:subject"},
		// Answering alice's comment under someone else's post: a reply to her.
		{"leaflet reply to a comment", "pub.leaflet.comment",
			`{"$type":"pub.leaflet.comment","plaintext":"same","subject":"at://` + bob + `/pub.leaflet.document/3m","reply":{"parent":"` + aliceComment + `"}}`,
			Reply, aliceComment, "pub.leaflet.comment:reply.parent"},
		{"leaflet post mentioning her", "pub.leaflet.document",
			`{"$type":"pub.leaflet.document","title":"Bluesky thread viewer","pages":[{"$type":"pub.leaflet.pages.linearDocument","blocks":[{"$type":"pub.leaflet.pages.linearDocument#block","block":{"$type":"pub.leaflet.blocks.text","plaintext":"Thanks to Alice for the idea","facets":[{"index":{"byteStart":10,"byteEnd":15},"features":[{"$type":"pub.leaflet.richtext.facet#didMention","did":"` + alice + `"}]}]}}]}]}`,
			Mention, "", "pub.leaflet.document:pages.blocks.block.facets.features.did"},
		{"leaflet post mentioning her in a list", "pub.leaflet.document",
			`{"$type":"pub.leaflet.document","title":"Credits","pages":[{"blocks":[{"block":{"$type":"pub.leaflet.blocks.unorderedList","children":[{"content":{"plaintext":"Alice","facets":[{"features":[{"did":"` + alice + `"}]}]}}]}}]}]}`,
			Mention, "", "pub.leaflet.document:pages.blocks.block.children.content.facets.features.did"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := Classify(commit(bob, tc.collection, tc.record), alice)
			if n == nil {
				t.Fatal("no notification")
			}
			if n.Type != tc.typ || n.SubjectURI != tc.subject || n.Source != tc.source {
				t.Errorf("got %s on %q from %q, want %s on %q from %q", n.Type, n.SubjectURI, n.Source, tc.typ, tc.subject, tc.source)
			}
		})
	}
}

// Without a kind, a source is typed by its collection's name, as before.
func TestKindForFallsBackToTheName(t *testing.T) {
	withKinds(t, map[string]string{"blog.pckt.mini.post:subject": "comment"})
	if got := KindFor("blog.pckt.mini.follow:subject"); got != Follow {
		t.Errorf("follow = %s", got)
	}
	if got := KindFor("blog.pckt.mini.post:subject"); got != Comment {
		t.Errorf("kind = %s", got)
	}
	if got := KindFor("blog.pckt.mini.post:elsewhere"); got != Generic {
		t.Errorf("unnamed = %s", got)
	}
}
