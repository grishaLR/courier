package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func rec(t *testing.T, s string) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

const me = "did:plc:me"

func blobJSON(cid, mime string) string {
	return `{"$type":"blob","ref":{"$link":"` + cid + `"},"mimeType":"` + mime + `","size":1}`
}

func TestFindImagesInAnyRecord(t *testing.T) {
	for name, c := range map[string]struct {
		record string
		want   []string // cid:alt per item
	}{
		"bluesky images": {
			`{"text":"hi","embed":{"$type":"app.bsky.embed.images","images":[
				{"alt":"a cat","aspectRatio":{"width":3,"height":4},"image":` + blobJSON("c1", "image/jpeg") + `},
				{"alt":"","image":` + blobJSON("c2", "image/png") + `}]}}`,
			[]string{"c1:a cat", "c2:"},
		},
		"quote with media": {
			`{"embed":{"$type":"app.bsky.embed.recordWithMedia","record":{"record":{"uri":"at://x/app.bsky.feed.post/1"}},
				"media":{"$type":"app.bsky.embed.images","images":[{"alt":"q","image":` + blobJSON("c3", "image/jpeg") + `}]}}}`,
			[]string{"c3:q"},
		},
		"link card thumbnail": {
			`{"embed":{"$type":"app.bsky.embed.external","external":{"uri":"https://x","title":"t","thumb":` + blobJSON("c4", "image/jpeg") + `}}}`,
			[]string{"c4:"},
		},
		"grain photo": {
			`{"$type":"social.grain.photo","alt":"door","aspectRatio":{"width":2000,"height":1333},"photo":` + blobJSON("c5", "image/jpeg") + `}`,
			[]string{"c5:door"},
		},
		"video": {
			`{"embed":{"$type":"app.bsky.embed.video","alt":"clip","video":` + blobJSON("c6", "video/mp4") + `}}`,
			[]string{"video:clip"},
		},
		"no media": {`{"text":"just words","facets":[]}`, nil},
	} {
		got := Find(me, rec(t, c.record))
		var keys []string
		for _, it := range got {
			switch it.Kind {
			case "image":
				if !strings.HasPrefix(it.Thumb, CDN+"/feed_thumbnail/plain/"+me+"/") || !strings.HasPrefix(it.Full, CDN+"/feed_fullsize/plain/"+me+"/") {
					t.Errorf("%s: urls %+v", name, it)
				}
				keys = append(keys, strings.TrimSuffix(strings.TrimPrefix(it.Thumb, CDN+"/feed_thumbnail/plain/"+me+"/"), "@jpeg")+":"+it.Alt)
			default:
				keys = append(keys, it.Kind+":"+it.Alt)
			}
		}
		if fmt.Sprint(keys) != fmt.Sprint(c.want) {
			t.Errorf("%s: got %v, want %v", name, keys, c.want)
		}
	}
	got := Find(me, rec(t, `{"alt":"door","aspectRatio":{"width":2000,"height":1333},"photo":`+blobJSON("c5", "image/jpeg")+`}`))
	if got[0].AspectRatio == nil || got[0].AspectRatio.Width != 2000 {
		t.Fatalf("aspect %+v", got[0].AspectRatio)
	}
}

func TestText(t *testing.T) {
	for record, want := range map[string]string{
		`{"text":"\n\nhello\nthere"}`:                       "hello\nthere",
		`{"body":"lgtm"}`:                                   "lgtm",
		`{"content":"good read"}`:                           "good read",
		`{"title":"protect black cats!","description":"x"}`: "protect black cats!\n\nx",
		`{"title":"just a title"}`:                          "just a title",
	} {
		if got := Text(rec(t, record)); got != want {
			t.Errorf("%s: %q", record, got)
		}
	}
	long := Text(rec(t, `{"text":"`+strings.Repeat("é", MaxText+5)+`"}`))
	if len([]rune(long)) != MaxText+1 {
		t.Fatalf("len %d", len([]rune(long)))
	}
}

// A Grain gallery holds no photos: its items link it to them.
func TestGalleryMediaVia(t *testing.T) {
	const gallery = "at://did:plc:me/social.grain.gallery/g1"
	records := map[string]string{
		gallery: `{"title":"protect black cats!","description":"defend"}`,
		"at://did:plc:me/social.grain.gallery.item/i1": `{"gallery":"` + gallery + `","item":"at://did:plc:me/social.grain.photo/p1","position":2}`,
		"at://did:plc:me/social.grain.gallery.item/i2": `{"gallery":"` + gallery + `","item":"at://did:plc:me/social.grain.photo/p2","position":1}`,
		"at://did:plc:me/social.grain.photo/p1":        `{"alt":"second","photo":` + blobJSON("p1cid", "image/jpeg") + `}`,
		"at://did:plc:me/social.grain.photo/p2":        `{"alt":"first","photo":` + blobJSON("p2cid", "image/jpeg") + `}`,
	}
	via, err := ParseVia("social.grain.gallery.item:gallery>item")
	if err != nil {
		t.Fatal(err)
	}
	d := &Details{
		Fetch: func(ctx context.Context, uri string) (map[string]interface{}, error) {
			if s, ok := records[uri]; ok {
				return rec(t, s), nil
			}
			return nil, nil
		},
		Backlinks: func(ctx context.Context, subject, source string, limit int) ([]string, int, error) {
			if subject != gallery || source != "social.grain.gallery.item:gallery" {
				t.Fatalf("backlinks %s %s", subject, source)
			}
			return []string{"at://did:plc:me/social.grain.gallery.item/i1", "at://did:plc:me/social.grain.gallery.item/i2"}, 17, nil
		},
		Via: map[string]Via{"social.grain.gallery": via},
	}
	s := d.Side(context.Background(), gallery)
	if s.Text != "protect black cats!\n\ndefend" || s.Count != 17 || s.Missing {
		t.Fatalf("%+v", s)
	}
	if len(s.Media) != 2 || s.Media[0].Alt != "first" || s.Media[1].Alt != "second" || s.Sensitive {
		t.Fatalf("order %+v", s)
	}
	// A photo its author labelled hides the gallery's media, though the
	// gallery itself isn't labelled.
	records["at://did:plc:me/social.grain.photo/p1"] = `{"alt":"second","photo":` + blobJSON("p1cid", "image/jpeg") +
		`,"labels":{"values":[{"val":"graphic-media"}]}}`
	if s := d.Side(context.Background(), gallery); !s.Sensitive {
		t.Fatalf("labelled photo: %+v", s)
	}
}

func TestSideMissingAndGone(t *testing.T) {
	fail := &Details{Fetch: func(context.Context, string) (map[string]interface{}, error) { return nil, errors.New("down") }}
	if s := fail.Side(context.Background(), "at://did:plc:x/app.bsky.feed.post/1"); !s.Missing {
		t.Fatalf("%+v", s)
	}
	gone := &Details{Fetch: func(context.Context, string) (map[string]interface{}, error) { return nil, nil }}
	if s := gone.Side(context.Background(), "at://did:plc:x/app.bsky.feed.post/1"); !s.Empty() {
		t.Fatalf("%+v", s)
	}
	// Many images: four shown, all counted.
	many := `{"embed":{"images":[`
	for i := 0; i < 6; i++ {
		if i > 0 {
			many += ","
		}
		many += `{"image":` + blobJSON(fmt.Sprint("c", i), "image/jpeg") + `}`
	}
	many += `]}}`
	d := &Details{Fetch: func(context.Context, string) (map[string]interface{}, error) { return rec(t, many), nil }}
	if s := d.Side(context.Background(), "at://did:plc:x/app.bsky.feed.post/1"); len(s.Media) != Shown || s.Count != 6 {
		t.Fatalf("%d shown, count %d", len(s.Media), s.Count)
	}
}

func TestParseVia(t *testing.T) {
	for _, bad := range []string{"", "a:b", "a>b", ":b>c", "a:>c", "a:b>"} {
		if _, err := ParseVia(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Media labelled adult or graphic, by its author or a moderation service,
// is marked so the apps hide it until tapped; an unchecked post is too.
func TestSensitive(t *testing.T) {
	photo := `"embed":{"images":[{"alt":"","image":` + blobJSON("c1", "image/jpeg") + `}]}`
	selfLabelled := `{"text":"x",` + photo + `,"labels":{"$type":"com.atproto.label.defs#selfLabels","values":[{"val":"nudity"}]}}`
	plain := `{"text":"x",` + photo + `}`
	textOnly := `{"text":"x","labels":{"values":[{"val":"porn"}]}}`
	const uri = "at://did:plc:x/app.bsky.feed.post/1"
	side := func(record string, labels Labels) Side {
		d := &Details{Fetch: func(context.Context, string) (map[string]interface{}, error) { return rec(t, record), nil }, Labels: labels}
		return d.Side(context.Background(), uri)
	}
	calls := 0
	none := func(context.Context, string) ([]string, error) { calls++; return nil, nil }
	if s := side(selfLabelled, none); !s.Sensitive || s.Missing {
		t.Fatalf("self-labelled: %+v", s)
	}
	if s := side(plain, none); s.Sensitive {
		t.Fatalf("plain: %+v", s)
	}
	moderated := func(context.Context, string) ([]string, error) { return []string{"graphic-media"}, nil }
	if s := side(plain, moderated); !s.Sensitive {
		t.Fatalf("labelled by a moderation service: %+v", s)
	}
	harmless := func(context.Context, string) ([]string, error) { return []string{"bot", "!no-unauthenticated"}, nil }
	if s := side(plain, harmless); s.Sensitive {
		t.Fatalf("labels that don't warn: %+v", s)
	}
	down := func(context.Context, string) ([]string, error) { return nil, errors.New("down") }
	if s := side(plain, down); !s.Sensitive || !s.Missing {
		t.Fatalf("unchecked: %+v", s)
	}
	calls = 0
	if s := side(textOnly, none); s.Sensitive || calls != 0 {
		t.Fatalf("no media, nothing to hide or check: %+v, %d calls", s, calls)
	}
}

// A Bluesky video gets the poster Bluesky's video service makes; another
// app's video has none.
func TestVideoPoster(t *testing.T) {
	video := `{"text":"x","embed":{"$type":"app.bsky.embed.video","video":` + blobJSON("vid1", "video/mp4") + `}}`
	d := &Details{Fetch: func(context.Context, string) (map[string]interface{}, error) { return rec(t, video), nil }}
	s := d.Side(context.Background(), "at://did:plc:x/app.bsky.feed.post/1")
	if len(s.Media) != 1 || s.Media[0].Thumb != "https://video.bsky.app/watch/did:plc:x/vid1/thumbnail.jpg" {
		t.Fatalf("bluesky video: %+v", s.Media)
	}
	s = d.Side(context.Background(), "at://did:plc:x/com.example.clip/1")
	if len(s.Media) != 1 || s.Media[0].Thumb != "" {
		t.Fatalf("other app's video: %+v", s.Media)
	}
}

// A document reads as its title and body: Leaflet's words are in blocks
// across pages (a list's in its children), standard.site's in textContent.
func TestDocumentText(t *testing.T) {
	var leaflet map[string]interface{}
	// Blocks as a real Leaflet post has them (Lab Notes 019, trimmed).
	if err := json.Unmarshal([]byte(`{"$type":"pub.leaflet.document","title":"Bluesky thread viewer","description":"Lab Notes 019","pages":[{"$type":"pub.leaflet.pages.linearDocument","blocks":[
		{"$type":"pub.leaflet.pages.linearDocument#block","block":{"$type":"pub.leaflet.blocks.text","facets":[],"plaintext":"We added a Bluesky thread viewer in Leaflet! It works for both:"}},
		{"$type":"pub.leaflet.pages.linearDocument#block","block":{"$type":"pub.leaflet.blocks.unorderedList","children":[{"$type":"pub.leaflet.blocks.unorderedList#listItem","children":[],"content":{"$type":"pub.leaflet.blocks.text","facets":[],"plaintext":"embeds within posts"}}]}},
		{"$type":"pub.leaflet.pages.linearDocument#block","block":{"$type":"pub.leaflet.blocks.bskyPost","postRef":{"uri":"at://did:plc:x/app.bsky.feed.post/3m"}}},
		{"$type":"pub.leaflet.pages.linearDocument#block","block":{"$type":"pub.leaflet.blocks.text","plaintext":"  "}}]}]}`), &leaflet); err != nil {
		t.Fatal(err)
	}
	want := "We added a Bluesky thread viewer in Leaflet! It works for both:\n\nembeds within posts"
	if got := DocumentText(leaflet); got != want {
		t.Errorf("leaflet body = %q", got)
	}
	if got := Text(leaflet); got != "Bluesky thread viewer\n\n"+want {
		t.Errorf("leaflet text = %q", got)
	}
	// standard.site, Leaflet's content inside it.
	std := map[string]interface{}{"title": "T", "textContent": "the body", "content": map[string]interface{}{"pages": []interface{}{}}}
	if got := Text(std); got != "T\n\nthe body" {
		t.Errorf("standard.site text = %q", got)
	}
	inner := map[string]interface{}{"title": "T", "content": map[string]interface{}{"$type": "pub.leaflet.content",
		"pages": []interface{}{map[string]interface{}{"blocks": []interface{}{map[string]interface{}{"block": map[string]interface{}{"plaintext": "inside"}}}}}}}
	if got := DocumentText(inner); got != "inside" {
		t.Errorf("leaflet content in standard.site = %q", got)
	}
	// Not a document: as before.
	if got := Text(map[string]interface{}{"text": "hi"}); got != "hi" {
		t.Errorf("post = %q", got)
	}
}

// A Leaflet comment's words are its plaintext.
func TestTextLeafletComment(t *testing.T) {
	rec := map[string]interface{}{
		"$type":     "pub.leaflet.comment",
		"plaintext": "  love the second stanza  ",
		"subject":   "at://did:plc:me/site.standard.document/3n",
	}
	if got := Text(rec); got != "love the second stanza" {
		t.Fatalf("%q", got)
	}
}

// Tangled's newer records hold their words in objects; an issue's expanded
// view is its title over its body.
func TestTextReadsTangledTextObjects(t *testing.T) {
	ticket := map[string]interface{}{
		"title": map[string]interface{}{"$type": "org.tangled.markup.markdown#inline", "text": "another new issue"},
		"body":  map[string]interface{}{"$type": "org.tangled.markup.markdown", "text": "testing notification on tangled"},
	}
	if got := Text(ticket); got != "another new issue\n\ntesting notification on tangled" {
		t.Fatalf("ticket: %q", got)
	}
	if got := Text(map[string]interface{}{"body": map[string]interface{}{"text": "looks good"}}); got != "looks good" {
		t.Fatalf("comment: %q", got)
	}
}
