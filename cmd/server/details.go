package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/grishalr/courier-social/api/handlers"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/detailslink"
	"github.com/grishalr/courier-social/internal/media"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/grishalr/courier-social/internal/resolver"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

const (
	// detailsLinkPerDevice: details fetched by link per device a minute.
	detailsLinkPerDevice = 60
	detailsBudget        = 4 * time.Second
	// An hour, so a deleted reply's words and photos don't linger a day.
	detailsTTL = time.Hour
)

// NotificationDetails is what "see more" shows: their record (the reply,
// comment or quote) and the subject (what they reacted to), each with its
// full text and media. A side with nothing to show is left out.
type NotificationDetails struct {
	Theirs  *media.Side `json:"theirs,omitempty"`
	Subject *media.Side `json:"subject,omitempty"`
	// Profile is who followed (or subscribed): the follow record itself
	// says nothing worth showing.
	Profile *ProfileCard `json:"profile,omitempty"`
}

// ProfileCard is the expanded view of a follow: who it is.
type ProfileCard struct {
	DID         string `json:"did"`
	Handle      string `json:"handle,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	Avatar      string `json:"avatar,omitempty"`
	Description string `json:"description,omitempty"`
	// Sensitive: the account is labelled adult or graphic: the apps hide
	// its avatar until tapped.
	Sensitive bool `json:"sensitive,omitempty"`
}

// profileTypes get a profile card in place of a record.
var profileTypes = map[classifier.NotificationType]bool{
	classifier.Follow:       true,
	classifier.Subscription: true,
}

type detailsDeps struct {
	reg     *registry.Registry
	rdb     *redis.Client
	details *media.Details
	// profile fetches a profile card; nil: only what the notification
	// already knows.
	profile func(ctx context.Context, did string) (*ProfileCard, error)
	// links checks the signed links pushes carry; nil: no link route.
	links *detailslink.Signer
}

// One record can notify several people about different subjects (a reply
// to Alice's post that mentions Bob), so the subject is part of the key.
func detailsKey(e *EnrichedNotification) string {
	return "details:" + e.URI + "|" + e.SubjectURI
}

// appViewLabels asks Bluesky's AppView for the labels on a Bluesky post
// (its own moderation's and others' it applies). Other records: none.
func appViewLabels(sc *svc.Client, base string) media.Labels {
	return func(ctx context.Context, uri string) ([]string, error) {
		if !strings.Contains(uri, "/app.bsky.feed.post/") {
			return nil, nil
		}
		var res struct {
			Posts []struct {
				Labels []struct {
					Val string `json:"val"`
				} `json:"labels"`
				// An account labelled adult as a whole, whatever its posts say.
				Author struct {
					Labels []struct {
						Val string `json:"val"`
					} `json:"labels"`
				} `json:"author"`
			} `json:"posts"`
		}
		u := strings.TrimRight(base, "/") + "/xrpc/app.bsky.feed.getPosts?" + url.Values{"uris": {uri}}.Encode()
		if err := sc.GetJSON(ctx, svc.AppView, u, &res); err != nil {
			return nil, err
		}
		var out []string
		for _, p := range res.Posts {
			for _, l := range p.Labels {
				out = append(out, l.Val)
			}
			for _, l := range p.Author.Labels {
				out = append(out, l.Val)
			}
		}
		return out, nil
	}
}

// streamWarnings are the content warnings on Stream.place, set for all of
// a streamer's streams, that the apps hide a picture for.
var streamWarnings = map[string]string{
	"nudity": "nudity", "sexuality": "sexual",
	"violence": "graphic-media", "death": "graphic-media", "suffering": "graphic-media",
}

// withStreamLabels adds streams to labels: a stream's record carries none
// of its own, so it's the streamer's account labels and their content
// warnings on Stream.place. Either unread is an error, which hides the
// thumbnail.
func withStreamLabels(labels media.Labels, profile func(ctx context.Context, did string) (*ProfileCard, error), fetch media.Fetch) media.Labels {
	return func(ctx context.Context, uri string) ([]string, error) {
		parsed, err := resolver.ParseATURI(uri)
		if err != nil || parsed.Collection != resolver.LiveCollection {
			return labels(ctx, uri)
		}
		p, err := profile(ctx, parsed.DID)
		if err != nil {
			return nil, err
		}
		if p.Sensitive {
			return []string{"!warn"}, nil
		}
		config, err := fetch(ctx, "at://"+parsed.DID+"/place.stream.metadata.configuration/self")
		if err != nil {
			return nil, err
		}
		set, _ := config["contentWarnings"].(map[string]interface{})
		warnings, _ := set["warnings"].([]interface{})
		var out []string
		for _, v := range warnings {
			s, _ := v.(string)
			_, name, _ := strings.Cut(s, "#")
			if l := streamWarnings[name]; l != "" {
				out = append(out, l)
			}
		}
		return out, nil
	}
}

// appViewProfile reads a profile card from Bluesky's AppView, which has
// every account's profile (Bluesky's or not, once it has one).
func appViewProfile(sc *svc.Client, base string) func(ctx context.Context, did string) (*ProfileCard, error) {
	return func(ctx context.Context, did string) (*ProfileCard, error) {
		var res struct {
			DID         string `json:"did"`
			Handle      string `json:"handle"`
			DisplayName string `json:"displayName"`
			Avatar      string `json:"avatar"`
			Description string `json:"description"`
			Labels      []struct {
				Val string `json:"val"`
			} `json:"labels"`
		}
		u := strings.TrimRight(base, "/") + "/xrpc/app.bsky.actor.getProfile?" + url.Values{"actor": {did}}.Encode()
		if err := sc.GetJSON(ctx, svc.AppView, u, &res); err != nil {
			return nil, err
		}
		var labels []string
		for _, l := range res.Labels {
			labels = append(labels, l.Val)
		}
		if res.Handle == "handle.invalid" {
			res.Handle = ""
		}
		return &ProfileCard{
			DID: did, Handle: res.Handle, DisplayName: res.DisplayName,
			Avatar: res.Avatar, Description: res.Description, Sensitive: media.Warns(labels),
		}, nil
	}
}

// constellationBacklinks lists records linking to subject at source.
func constellationBacklinks(sc *svc.Client, base string) media.Backlinks {
	return func(ctx context.Context, subject, source string, limit int) ([]string, int, error) {
		q := url.Values{"subject": {subject}, "source": {source}, "limit": {strconv.Itoa(limit)}}
		var res struct {
			Total   int `json:"total"`
			Records []struct {
				DID        string `json:"did"`
				Collection string `json:"collection"`
				RKey       string `json:"rkey"`
			} `json:"records"`
		}
		if err := sc.GetJSON(ctx, svc.Constellation, strings.TrimRight(base, "/")+"/xrpc/blue.microcosm.links.getBacklinks?"+q.Encode(), &res); err != nil {
			return nil, 0, err
		}
		out := make([]string, 0, len(res.Records))
		for _, r := range res.Records {
			out = append(out, "at://"+r.DID+"/"+r.Collection+"/"+r.RKey)
		}
		return out, res.Total, nil
	}
}

// details reads a notification's two sides, from the cache when it has
// them. A side that failed is marked missing and not cached.
func (d detailsDeps) get(ctx context.Context, e *EnrichedNotification) *NotificationDetails {
	if raw, err := d.rdb.Get(ctx, detailsKey(e)).Bytes(); err == nil {
		var cached NotificationDetails
		if json.Unmarshal(raw, &cached) == nil {
			return &cached
		}
	}
	ctx, cancel := context.WithTimeout(ctx, detailsBudget)
	defer cancel()
	if profileTypes[e.Type] {
		return d.profileDetails(ctx, e)
	}
	var theirs, subject media.Side
	done := make(chan struct{})
	go func() {
		defer close(done)
		theirs = d.theirSide(ctx, e)
	}()
	if strings.HasPrefix(e.SubjectURI, "at://") && e.SubjectURI != e.URI {
		subject = d.details.Side(ctx, e.SubjectURI)
	}
	<-done
	out := &NotificationDetails{}
	if !theirs.Empty() {
		out.Theirs = &theirs
	}
	if !subject.Empty() {
		out.Subject = &subject
	}
	if !theirs.Missing && !subject.Missing {
		if data, err := json.Marshal(out); err == nil {
			d.rdb.Set(context.WithoutCancel(ctx), detailsKey(e), data, detailsTTL)
		}
	}
	return out
}

// theirSide is their record's side: the record itself, or where its
// words are (a Leaflet reply is a post of its own, named in document), or
// a status, its emoji a picture.
func (d detailsDeps) theirSide(ctx context.Context, e *EnrichedNotification) media.Side {
	switch e.Collection {
	case "pub.leaflet.interactions.reply":
		rec, err := d.details.Fetch(ctx, e.URI)
		if err != nil {
			return media.Side{URI: e.URI, Missing: true}
		}
		if doc, _ := rec["document"].(string); strings.HasPrefix(doc, "at://") {
			return d.details.Side(ctx, doc)
		}
	case resolver.StatusCollection:
		rec, err := d.details.Fetch(ctx, e.URI)
		if err != nil {
			return media.Side{URI: e.URI, Missing: true}
		}
		if rec == nil {
			return media.Side{URI: e.URI} // deleted
		}
		return statusSide(e.URI, rec)
	}
	return d.details.Side(ctx, e.URI)
}

// statusSide is a status: its line, and a custom emoji as its picture.
func statusSide(uri string, rec map[string]interface{}) media.Side {
	s := media.Side{URI: uri, Text: resolver.StatusText(rec)}
	emoji, _ := rec["emoji"].(string)
	if img := resolver.StatusEmojiImage(emoji); img != "" {
		name := strings.TrimPrefix(emoji, "custom:")
		name = name[strings.LastIndex(name, "/")+1:] // a pack's emoji: its own name
		s.Media = []media.Item{{Kind: "image", Thumb: img, Full: img, Alt: strings.ReplaceAll(name, "-", " "),
			AspectRatio: &media.Aspect{Width: 1, Height: 1}}}
		s.Count = 1
	}
	return s
}

// profileDetails is a follow's expanded view: who followed. With no
// profile service, or when it fails, it's what the notification knows
// (no bio), and isn't cached.
func (d detailsDeps) profileDetails(ctx context.Context, e *EnrichedNotification) *NotificationDetails {
	if d.profile != nil {
		if p, err := d.profile(ctx, e.FromDID); err == nil && p != nil {
			out := &NotificationDetails{Profile: p}
			if data, err := json.Marshal(out); err == nil {
				d.rdb.Set(context.WithoutCancel(ctx), detailsKey(e), data, detailsTTL)
			}
			return out
		}
	}
	// No avatar: without the profile service, whether it's labelled
	// adult or graphic isn't known.
	return &NotificationDetails{Profile: &ProfileCard{
		DID: e.FromDID, Handle: e.FromHandle, DisplayName: e.FromName,
	}}
}

// POST /notifications/details {uri}: only for a notification in the
// caller's own inbox, so it can't fetch arbitrary records.
func detailsHandler(d detailsDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		did := handlers.AuthedDID(r)
		if did == "" {
			http.Error(w, `{"error":"authentication required"}`, http.StatusUnauthorized)
			return
		}
		var req struct {
			URI string `json:"uri"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || req.URI == "" {
			http.Error(w, `{"error":"uri is required"}`, http.StatusBadRequest)
			return
		}
		d.serve(w, r, did, req.URI)
	}
}

// POST /notifications/details/link {t, expanded}: the same, for the
// phone's notification extensions, which have the link the push carried
// instead of a session. expanded: someone opened the notification to see
// more (iOS's long-press); that counts as using the device. Android builds
// its expanded view when the push arrives, so it doesn't say.
func detailsLinkHandler(d detailsDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			T        string `json:"t"`
			Expanded bool   `json:"expanded"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || req.T == "" {
			http.Error(w, `{"error":"t is required"}`, http.StatusBadRequest)
			return
		}
		c, err := d.links.Verify(req.T)
		if err != nil {
			status := http.StatusForbidden
			if err == detailslink.ErrExpired {
				status = http.StatusGone
			}
			http.Error(w, `{"error":"`+err.Error()+`"}`, status)
			return
		}
		// The link lasts only as long as the device it was sent to: one
		// signed out or swept can't read the account's notifications.
		if dev, err := d.reg.Device(r.Context(), c.DID, c.Device); err != nil || dev == nil {
			http.Error(w, `{"error":"device signed out"}`, http.StatusForbidden)
			return
		}
		// Per device: a burst of pushes is fine, a loop isn't.
		key := fmt.Sprintf("details_link_rate:%s|%s:%d", c.DID, c.Device, time.Now().Unix()/60)
		if n, err := d.rdb.Incr(r.Context(), key).Result(); err == nil {
			if n == 1 {
				d.rdb.Expire(r.Context(), key, 2*time.Minute)
			}
			if n > detailsLinkPerDevice {
				http.Error(w, `{"error":"too many requests"}`, http.StatusTooManyRequests)
				return
			}
		}
		if req.Expanded {
			if _, err := d.reg.MarkActive(r.Context(), c.DID, c.Device); err != nil {
				log.Printf("details: marking %s's %s active: %v", c.DID, c.Device, err)
			}
		}
		d.serve(w, r, c.DID, c.URI)
	}
}

// serve answers with the details of did's notification uri.
func (d detailsDeps) serve(w http.ResponseWriter, r *http.Request, did, uri string) {
	raw, err := d.reg.FindNotification(r.Context(), did, uri)
	if err != nil {
		http.Error(w, `{"error":"failed to read notifications"}`, http.StatusInternalServerError)
		return
	}
	if raw == nil {
		http.Error(w, `{"error":"notification not found"}`, http.StatusNotFound)
		return
	}
	var e EnrichedNotification
	if err := json.Unmarshal(raw, &e); err != nil {
		http.Error(w, `{"error":"notification unreadable"}`, http.StatusInternalServerError)
		return
	}
	out := d.get(r.Context(), &e)
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(out); err != nil {
		log.Printf("details: write: %v", err)
	}
}

// newDetails builds the details reader from the catalog's mediaVia.
func newDetails(fetch media.Fetch, backlinks media.Backlinks, labels media.Labels) *media.Details {
	via := map[string]media.Via{}
	for col, s := range registry.MediaVia() {
		v, err := media.ParseVia(s)
		if err != nil {
			log.Printf("catalog: %v", err)
			continue
		}
		via[col] = v
	}
	return &media.Details{Fetch: fetch, Backlinks: backlinks, Via: via, Labels: labels}
}
