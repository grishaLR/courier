package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/grishalr/courier-social/api/handlers"
	"github.com/grishalr/courier-social/internal/media"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

const (
	detailsBudget = 4 * time.Second
	// An hour, so a deleted reply's words and photos don't linger a day.
	detailsTTL = time.Hour
)

// NotificationDetails is what "see more" shows: their record (the reply,
// comment or quote) and the subject (what they reacted to), each with its
// full text and media. A side with nothing to show is left out.
type NotificationDetails struct {
	Theirs  *media.Side `json:"theirs,omitempty"`
	Subject *media.Side `json:"subject,omitempty"`
}

type detailsDeps struct {
	reg     *registry.Registry
	rdb     *redis.Client
	details *media.Details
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
	var theirs, subject media.Side
	done := make(chan struct{})
	go func() {
		defer close(done)
		theirs = d.details.Side(ctx, e.URI)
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
		raw, err := d.reg.FindNotification(r.Context(), did, req.URI)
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
