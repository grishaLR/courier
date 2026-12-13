// Package media finds what a notification's records show: their full text
// and their images and videos, as links any app can load. Images are blobs
// in a record, served by Bluesky's image CDN, which serves any account's
// blobs (checked with a Grain photo), so no app needs its own handling.
// Records that hold their media elsewhere (a Grain gallery lists none of
// its photos; gallery items link gallery to photo) are followed with the
// catalog's mediaVia, through Constellation.
package media

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// CDN serves blobs at <CDN>/<preset>/plain/<did>/<cid>@jpeg.
const CDN = "https://cdn.bsky.app/img"

// Shown is how many media items a side carries; Count says how many there are.
const Shown = 4

// Item is one image or video.
type Item struct {
	Kind        string  `json:"kind"`            // "image" or "video"
	Thumb       string  `json:"thumb,omitempty"` // empty for a video without a poster
	Full        string  `json:"full,omitempty"`
	Alt         string  `json:"alt,omitempty"`
	AspectRatio *Aspect `json:"aspectRatio,omitempty"`
	cid         string  // a video's blob, for its poster
}

type Aspect struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Side is one record's details: theirs (the reply, comment or quote) or
// the subject (what they reacted to).
type Side struct {
	URI     string `json:"uri"`
	Text    string `json:"text,omitempty"`
	Media   []Item `json:"media,omitempty"`
	Count   int    `json:"mediaCount,omitempty"`
	Missing bool   `json:"missing,omitempty"` // a fetch failed: try again later
	// Sensitive: labelled adult or graphic (by its author or a moderation
	// service), or the label check failed. The apps hide its media until
	// tapped.
	Sensitive bool `json:"sensitive,omitempty"`
}

// warn are the label values whose media the apps hide until tapped:
// Bluesky's adult and graphic labels, and the generic hide/warn ones.
var warn = map[string]bool{
	"porn": true, "sexual": true, "nudity": true, "graphic-media": true, "gore": true,
	"!hide": true, "!warn": true,
}

// Warns reports whether any of the label values asks for a warning.
func Warns(labels []string) bool {
	for _, l := range labels {
		if warn[l] {
			return true
		}
	}
	return false
}

// SelfLabels are the labels a record's author put on it
// (com.atproto.label.defs#selfLabels in its "labels" field).
func SelfLabels(record map[string]interface{}) []string {
	l, _ := record["labels"].(map[string]interface{})
	vals, _ := l["values"].([]interface{})
	var out []string
	for _, v := range vals {
		if m, ok := v.(map[string]interface{}); ok {
			if s, _ := m["val"].(string); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// Empty reports whether there's nothing to show.
func (s Side) Empty() bool { return s.Text == "" && len(s.Media) == 0 && !s.Missing }

// Find returns the images and videos in a record by did, in a stable order
// (fields by name, arrays in order).
func Find(did string, record map[string]interface{}) []Item {
	var out []Item
	walk(did, record, nil, &out)
	return out
}

func walk(did string, v interface{}, parent map[string]interface{}, out *[]Item) {
	switch n := v.(type) {
	case map[string]interface{}:
		if item, ok := blob(did, n, parent); ok {
			*out = append(*out, item)
			return
		}
		keys := make([]string, 0, len(n))
		for k := range n {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			walk(did, n[k], n, out)
		}
	case []interface{}:
		for _, e := range n {
			walk(did, e, parent, out)
		}
	}
}

// blob turns a blob object into an item; alt text and aspect ratio come
// from the object holding it (Bluesky's image and video embeds, Grain).
func blob(did string, n, parent map[string]interface{}) (Item, bool) {
	if t, _ := n["$type"].(string); t != "blob" {
		if _, legacy := n["cid"].(string); !legacy || n["mimeType"] == nil {
			return Item{}, false
		}
	}
	mime, _ := n["mimeType"].(string)
	cid := ""
	if ref, ok := n["ref"].(map[string]interface{}); ok {
		cid, _ = ref["$link"].(string)
	}
	if cid == "" {
		cid, _ = n["cid"].(string)
	}
	if cid == "" || !strings.HasPrefix(did, "did:") {
		return Item{}, false
	}
	var item Item
	switch {
	case strings.HasPrefix(mime, "image/"):
		item = Item{
			Kind:  "image",
			Thumb: fmt.Sprintf("%s/feed_thumbnail/plain/%s/%s@jpeg", CDN, did, cid),
			Full:  fmt.Sprintf("%s/feed_fullsize/plain/%s/%s@jpeg", CDN, did, cid),
		}
	case strings.HasPrefix(mime, "video/"):
		item = Item{Kind: "video", cid: cid}
	default:
		return Item{}, false
	}
	if parent != nil {
		item.Alt, _ = parent["alt"].(string)
		if ar, ok := parent["aspectRatio"].(map[string]interface{}); ok {
			w, _ := ar["width"].(float64)
			h, _ := ar["height"].(float64)
			if w > 0 && h > 0 {
				item.AspectRatio = &Aspect{Width: int(w), Height: int(h)}
			}
		}
	}
	return item, true
}

// MaxText caps a side's text.
const MaxText = 2000

// Text is a record's own words in full: the first of its usual text
// fields, with a title's description after it. A document (Leaflet, pckt,
// standard.site) reads as its title and body.
func Text(record map[string]interface{}) string {
	// A field is a string or, in Tangled's newer records, an object
	// holding one ({"$type": "org.tangled.markup...", "text": …}).
	get := func(k string) string {
		switch v := record[k].(type) {
		case string:
			return strings.TrimSpace(v)
		case map[string]interface{}:
			s, _ := v["text"].(string)
			return strings.TrimSpace(s)
		}
		return ""
	}
	text := ""
	if body := DocumentText(record); body != "" {
		text = body
		if title := get("title"); title != "" {
			text = title + "\n\n" + body
		}
	}
	// plaintext: a Leaflet comment's words.
	for _, k := range []string{"text", "plaintext", "body", "content", "description", "title", "name"} {
		if text != "" {
			break
		}
		text = get(k)
	}
	if title, desc := get("title"), get("description"); title != "" && desc != "" && text == desc {
		text = title + "\n\n" + desc
	}
	// An issue: its title over what it says.
	if title, body := get("title"), get("body"); title != "" && body != "" && text == body {
		text = title + "\n\n" + body
	}
	if r := []rune(text); len(r) > MaxText {
		text = string(r[:MaxText]) + "…"
	}
	return text
}

// DocumentText is a long-form document's body: standard.site's
// textContent, or the plaintext of its blocks in order (Leaflet keeps its
// words in pages of blocks, lists nesting theirs in children). "" for a
// record that isn't one.
func DocumentText(record map[string]interface{}) string {
	if s, _ := record["textContent"].(string); strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	pages, ok := record["pages"]
	if !ok {
		if content, _ := record["content"].(map[string]interface{}); content != nil {
			pages, ok = content["pages"]
		}
	}
	if !ok {
		return ""
	}
	var paras []string
	n := 0
	var walk func(v interface{})
	walk = func(v interface{}) {
		if n > MaxText {
			return
		}
		switch x := v.(type) {
		case []interface{}:
			for _, e := range x {
				walk(e)
			}
		case map[string]interface{}:
			if s, _ := x["plaintext"].(string); strings.TrimSpace(s) != "" {
				paras = append(paras, strings.TrimSpace(s))
				n += len(s)
			}
			for _, k := range []string{"blocks", "block", "children", "content"} {
				if c, ok := x[k]; ok {
					walk(c)
				}
			}
		}
	}
	walk(pages)
	return strings.Join(paras, "\n\n")
}

// Via says how to reach media held by other records: records linking to
// this one at Source ("collection:path"), each pointing at Follow (a path
// holding the media record's at-uri). Parsed from "col:path>follow".
type Via struct {
	Source string
	Follow string
}

// ParseVia reads a catalog mediaVia value.
func ParseVia(s string) (Via, error) {
	src, follow, ok := strings.Cut(s, ">")
	col, path, ok2 := strings.Cut(src, ":")
	if !ok || !ok2 || col == "" || path == "" || follow == "" {
		return Via{}, fmt.Errorf("mediaVia %q: want collection:path>field", s)
	}
	return Via{Source: src, Follow: follow}, nil
}

// VideoThumb is the poster Bluesky's video service makes for a video it
// processed: only videos posted through Bluesky have one.
const VideoThumb = "https://video.bsky.app/watch/%s/%s/thumbnail.jpg"

// Labels returns the labels a moderation service put on a record (nil
// when it has none, or none it would know of).
type Labels func(ctx context.Context, uri string) ([]string, error)

// Fetch gets a record by at-uri: nil, nil when it's gone.
type Fetch func(ctx context.Context, uri string) (map[string]interface{}, error)

// Backlinks lists the at-uris of records linking to subject at source,
// newest first, and how many there are.
type Backlinks func(ctx context.Context, subject, source string, limit int) ([]string, int, error)

// Details reads sides.
type Details struct {
	Fetch     Fetch
	Backlinks Backlinks      // nil: no mediaVia
	Via       map[string]Via // by collection
	MaxVia    int            // links followed per record (default 10)
	Labels    Labels         // nil: self-labels only
}

// Side fetches uri and finds its text and media.
func (d *Details) Side(ctx context.Context, uri string) Side {
	s := Side{URI: uri}
	did, col, ok := split(uri)
	if !ok {
		return s
	}
	rec, err := d.Fetch(ctx, uri)
	if err != nil {
		s.Missing = true
		return s
	}
	if rec == nil {
		return s // deleted
	}
	s.Text = Text(rec)
	items := Find(did, rec)
	if strings.HasPrefix(col, "app.bsky.") {
		for i := range items {
			if items[i].Kind == "video" && items[i].Thumb == "" && items[i].cid != "" {
				items[i].Thumb = fmt.Sprintf(VideoThumb, did, items[i].cid)
			}
		}
	}
	count := len(items)
	viaWarns := false
	if via, ok := d.Via[col]; ok && d.Backlinks != nil {
		more, total, warns, err := d.via(ctx, uri, via)
		viaWarns = warns
		if err != nil {
			s.Missing = true
		}
		items = append(items, more...)
		count += max(total, len(more))
	}
	if len(items) > Shown {
		items = items[:Shown]
	}
	s.Media, s.Count = items, count
	if len(items) > 0 {
		s.Sensitive = viaWarns || Warns(SelfLabels(rec))
		if !s.Sensitive && d.Labels != nil {
			labels, err := d.Labels(ctx, uri)
			if err != nil {
				// Unchecked: hide the media rather than risk it, and don't
				// cache this answer.
				s.Sensitive, s.Missing = true, true
			} else {
				s.Sensitive = Warns(labels)
			}
		}
	}
	return s
}

// via follows links to the records holding uri's media, in their own
// order (a "position" field) when they have one. warns: one of those
// records (a link or a photo) is self-labelled adult or graphic.
func (d *Details) via(ctx context.Context, uri string, v Via) (items []Item, total int, warns bool, err error) {
	limit := d.MaxVia
	if limit <= 0 {
		limit = 10
	}
	links, total, err := d.Backlinks(ctx, uri, v.Source, limit)
	if err != nil {
		return nil, 0, false, err
	}
	type hop struct {
		pos   float64
		order int
		items []Item
		warns bool
	}
	hops := make([]hop, len(links))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failed error
	for i, link := range links {
		wg.Add(1)
		go func(i int, link string) {
			defer wg.Done()
			h := hop{pos: 1e18, order: i}
			defer func() { hops[i] = h }()
			rec, err := d.Fetch(ctx, link)
			if err != nil || rec == nil {
				if err != nil {
					mu.Lock()
					failed = err
					mu.Unlock()
				}
				return
			}
			if p, ok := rec["position"].(float64); ok {
				h.pos = p
			}
			target, _ := rec[v.Follow].(string)
			tdid, _, ok := split(target)
			if !ok {
				return
			}
			trec, err := d.Fetch(ctx, target)
			if err != nil || trec == nil {
				if err != nil {
					mu.Lock()
					failed = err
					mu.Unlock()
				}
				return
			}
			h.items = Find(tdid, trec)
			h.warns = Warns(SelfLabels(rec)) || Warns(SelfLabels(trec))
		}(i, link)
	}
	wg.Wait()
	sort.SliceStable(hops, func(a, b int) bool {
		if hops[a].pos != hops[b].pos {
			return hops[a].pos < hops[b].pos
		}
		return hops[a].order < hops[b].order
	})
	for _, h := range hops {
		items = append(items, h.items...)
		warns = warns || h.warns
	}
	return items, total, warns, failed
}

// split reads an at-uri's DID and collection.
func split(uri string) (did, collection string, ok bool) {
	parts := strings.SplitN(strings.TrimPrefix(uri, "at://"), "/", 3)
	if !strings.HasPrefix(uri, "at://") || len(parts) != 3 || !strings.HasPrefix(parts[0], "did:") {
		return "", "", false
	}
	return parts[0], parts[1], true
}
