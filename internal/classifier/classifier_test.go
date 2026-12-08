package classifier

import "testing"

// A quote with an image or video wraps the quoted post one level further
// in (app.bsky.embed.recordWithMedia); it's a quote all the same.
func TestQuotes(t *testing.T) {
	quoted := "at://" + alice + "/app.bsky.feed.post/3mxk4ubvur22l"
	for name, record := range map[string]string{
		"plain": `{"text":"this","embed":{"$type":"app.bsky.embed.record","record":{"uri":"` + quoted + `","cid":"bafy"}}}`,
		"with media": `{"text":"this","embed":{"$type":"app.bsky.embed.recordWithMedia",
			"media":{"$type":"app.bsky.embed.images","images":[{"alt":"","image":{"$type":"blob"}}]},
			"record":{"$type":"app.bsky.embed.record","record":{"uri":"` + quoted + `","cid":"bafy"}}}}`,
	} {
		n := Classify(commit(bob, "app.bsky.feed.post", record), alice)
		if n == nil || n.Type != Quote || n.SubjectURI != quoted {
			t.Errorf("%s: %+v", name, n)
		}
		if n := Classify(commit(bob, "app.bsky.feed.post", record), carol); n != nil {
			t.Errorf("%s: someone else's post quoted: %+v", name, n)
		}
	}
}
