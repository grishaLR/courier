package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/grishalr/courier-social/internal/media"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

// AppCatalogEntry holds minimal app info for deep link resolution.
type AppCatalogEntry struct {
	AppURL           string
	CollectionPrefix string
}

// Resolver resolves AT URIs into web-accessible deep links.
type Resolver struct {
	rdb    *redis.Client
	sc     *svc.Client
	plcURL string
	// SlingshotURL is microcosm's record and identity cache, tried before
	// PLC and PDSes. Empty skips it.
	SlingshotURL string

	// Cache PDS endpoints: DID → PDS URL
	pdsMu    sync.RWMutex
	pdsCache map[string]string

	// App catalog for fallback deep links
	catalog map[string]AppCatalogEntry
}

func New(rdb *redis.Client, sc *svc.Client) *Resolver {
	return &Resolver{
		rdb:    rdb,
		plcURL: "https://plc.directory",
		// SlingshotURL is set by the caller (SLINGSHOT_URL).
		sc:       sc,
		pdsCache: make(map[string]string),
		catalog:  make(map[string]AppCatalogEntry),
	}
}

// SetCatalog loads app catalog entries for deep link fallback resolution.
func (r *Resolver) SetCatalog(entries map[string]AppCatalogEntry) {
	r.catalog = entries
}

// matchCatalog finds the best matching app URL for a collection.
func (r *Resolver) matchCatalog(collection string) string {
	bestLen := 0
	bestURL := ""
	for prefix, entry := range r.catalog {
		if len(prefix) > bestLen && len(collection) >= len(prefix) && collection[:len(prefix)] == prefix {
			bestLen = len(prefix)
			bestURL = entry.AppURL
		}
	}
	return bestURL
}

type ATURI struct {
	DID        string
	Collection string
	RKey       string
}

func ParseATURI(uri string) (*ATURI, error) {
	stripped := strings.TrimPrefix(uri, "at://")
	parts := strings.SplitN(stripped, "/", 3)
	if len(parts) != 3 {
		return nil, fmt.Errorf("invalid AT URI: %s", uri)
	}
	return &ATURI{DID: parts[0], Collection: parts[1], RKey: parts[2]}, nil
}

// ResolveDeepLink takes an AT URI and returns a web URL for it.
func (r *Resolver) ResolveDeepLink(ctx context.Context, atURI string) string {
	parsed, err := ParseATURI(atURI)
	if err != nil {
		return ""
	}

	handle := r.resolveHandle(ctx, parsed.DID)
	if handle == "" {
		handle = parsed.DID
	}

	// Check known collection → URL mappings
	switch {
	case strings.HasPrefix(parsed.Collection, "app.bsky.feed.post"):
		return fmt.Sprintf("https://bsky.app/profile/%s/post/%s", handle, parsed.RKey)

	case strings.HasPrefix(parsed.Collection, "app.bsky.feed.like"),
		strings.HasPrefix(parsed.Collection, "app.bsky.feed.repost"):
		// Like/repost: fetch the record to get the subject post URI
		record := r.fetchRecord(ctx, parsed)
		if record != nil {
			if subjectURI := extractJSONString(record, "subject", "uri"); subjectURI != "" {
				return r.ResolveDeepLink(ctx, subjectURI)
			}
		}
		return fmt.Sprintf("https://bsky.app/profile/%s", handle)

	case strings.HasPrefix(parsed.Collection, "app.bsky.graph.follow"):
		return fmt.Sprintf("https://bsky.app/profile/%s", handle)

	// Comments before issues: "sh.tangled.repo.issue.comment" would
	// otherwise be taken for an issue.
	case parsed.Collection == "sh.tangled.repo.issue.comment",
		parsed.Collection == "sh.tangled.repo.pull.comment",
		parsed.Collection == "sh.tangled.repo.comment", // older name
		parsed.Collection == "sh.tangled.feed.comment",
		parsed.Collection == "org.tangled.feed.comment":
		return r.resolveTangledComment(ctx, parsed, handle)

	case strings.HasPrefix(parsed.Collection, "sh.tangled.repo.issue"):
		return r.resolveTangledIssue(ctx, parsed, handle)

	case strings.HasPrefix(parsed.Collection, "sh.tangled.repo.pull"):
		return r.resolveTangledPR(ctx, parsed, handle)

	// An issue in the newer model: written into the repo's own DID.
	case parsed.Collection == "org.tangled.track.ticket":
		return r.resolveTangledTicket(ctx, parsed)

	// A star opens the repo starred, not the person who starred it.
	case parsed.Collection == "sh.tangled.feed.star",
		parsed.Collection == "org.tangled.feed.star":
		if link := r.resolveTangledStar(ctx, parsed); link != "" {
			return link
		}
		return fmt.Sprintf("https://tangled.org/%s", handle)

	case strings.HasPrefix(parsed.Collection, "sh.tangled"),
		strings.HasPrefix(parsed.Collection, "org.tangled"):
		return fmt.Sprintf("https://tangled.org/%s", handle)

	// An invite opens the event it's to.
	case parsed.Collection == "community.lexicon.calendar.unspecced.invite":
		if record := r.fetchRecord(ctx, parsed); record != nil {
			if event := extractJSONString(record, "subject", "uri"); event != "" {
				return r.ResolveDeepLink(ctx, event)
			}
		}
		return fmt.Sprintf("https://atmo.rsvp/p/%s", handle)

	case strings.HasPrefix(parsed.Collection, "community.lexicon.calendar"):
		// Try to extract the event's own web URL from uris array
		if record := r.fetchRecord(ctx, parsed); record != nil {
			if webURL := extractEventWebURL(record); webURL != "" {
				return webURL
			}
		}
		return fmt.Sprintf("https://atmo.rsvp/p/%s/e/%s", handle, parsed.RKey)

	case strings.HasPrefix(parsed.Collection, "com.whtwnd.blog"):
		return fmt.Sprintf("https://whtwnd.com/%s/%s", handle, parsed.RKey)

	case strings.HasPrefix(parsed.Collection, "fyi.unravel.frontpage"):
		return fmt.Sprintf("https://frontpage.fyi/post/%s/%s", handle, parsed.RKey)

	case strings.HasPrefix(parsed.Collection, "events.smokesignal"):
		return fmt.Sprintf("https://smokesignal.events/%s/%s", parsed.DID, parsed.RKey)

	case strings.HasPrefix(parsed.Collection, "blue.pico"):
		return fmt.Sprintf("https://pico.blue/%s", handle)

	// A reply is a post of its own: open it.
	case parsed.Collection == "pub.leaflet.interactions.reply":
		if record := r.fetchRecord(ctx, parsed); record != nil {
			if doc := extractJSONString(record, "document"); doc != "" {
				if d, err := ParseATURI(doc); err == nil {
					return fmt.Sprintf("https://leaflet.pub/p/%s/%s", d.DID, d.RKey)
				}
			}
		}
		return "https://leaflet.pub/notifications"

	case parsed.Collection == "pub.leaflet.document":
		return fmt.Sprintf("https://leaflet.pub/p/%s/%s", parsed.DID, parsed.RKey)

	case parsed.Collection == "pub.leaflet.publication":
		return fmt.Sprintf("https://leaflet.pub/lish/%s/%s", parsed.DID, parsed.RKey)

	// A subscriber opens the publication they subscribed to.
	case parsed.Collection == "pub.leaflet.graph.subscription":
		if record := r.fetchRecord(ctx, parsed); record != nil {
			if pub := extractJSONString(record, "publication"); pub != "" {
				if p, err := ParseATURI(pub); err == nil {
					return fmt.Sprintf("https://leaflet.pub/lish/%s/%s", p.DID, p.RKey)
				}
			}
		}
		return "https://leaflet.pub/notifications"

	case parsed.Collection == "blog.pckt.mini.post":
		return fmt.Sprintf("https://pckt.blog/n/%s/%s", parsed.DID, parsed.RKey)

	// A streamer has one page, whichever stream is on.
	case parsed.Collection == LiveCollection:
		return "https://stream.place/" + parsed.DID

	case parsed.Collection == StatusCollection:
		return fmt.Sprintf("https://status.zzstoatzz.io/status/%s/%s", parsed.DID, parsed.RKey)

	case strings.HasPrefix(parsed.Collection, "pub.leaflet.interactions"),
		strings.HasPrefix(parsed.Collection, "pub.leaflet.comment"):
		// Interaction records: resolve to the subject publication page
		record := r.fetchRecord(ctx, parsed)
		if record != nil {
			if subjectURI := extractJSONString(record, "subject"); subjectURI != "" {
				if sub, err := ParseATURI(subjectURI); err == nil {
					subHandle := r.resolveHandle(ctx, sub.DID)
					if subHandle == "" {
						subHandle = sub.DID
					}
					return fmt.Sprintf("https://leaflet.pub/p/%s/%s", subHandle, sub.RKey)
				}
			}
		}
		return "https://leaflet.pub/notifications"

	case strings.HasPrefix(parsed.Collection, "pub.leaflet"):
		return "https://leaflet.pub/notifications"

	case strings.HasPrefix(parsed.Collection, "site.standard"):
		// Documents have a "site" field and optional "path" field
		// "site" can be an https:// URL or an at:// URI to a publication record
		if record := r.fetchRecord(ctx, parsed); record != nil {
			site := extractJSONString(record, "site")
			path := extractJSONString(record, "path")
			log.Printf("resolver: site.standard doc site=%q path=%q", site, path)

			// If site is an AT-URI, resolve the publication to get its web URL
			if site != "" && strings.HasPrefix(site, "at://") {
				if pubParsed, err := ParseATURI(site); err == nil {
					if pubRecord := r.fetchRecord(ctx, pubParsed); pubRecord != nil {
						if pubURL := extractJSONString(pubRecord, "url"); pubURL != "" {
							site = pubURL
						}
					}
				}
			}

			if site != "" && strings.HasPrefix(site, "https://") {
				site = strings.TrimRight(site, "/")
				if path != "" {
					if !strings.HasPrefix(path, "/") {
						path = "/" + path
					}
					return site + path
				}
				return fmt.Sprintf("%s/%s", site, parsed.RKey)
			}
		}
		return fmt.Sprintf("https://standard.site/%s/%s", handle, parsed.RKey)

	case strings.HasPrefix(parsed.Collection, "social.arabica"):
		// Likes/interactions: resolve the subject to get the brewer/recipe URI
		if record := r.fetchRecord(ctx, parsed); record != nil {
			if subjectURI := extractJSONString(record, "subject", "uri"); subjectURI != "" {
				if sub, err := ParseATURI(subjectURI); err == nil {
					subHandle := r.resolveHandle(ctx, sub.DID)
					if subHandle == "" {
						subHandle = sub.DID
					}
					// Extract the record type from collection (e.g., "brewer" from "social.arabica.alpha.brewer")
					parts := strings.Split(sub.Collection, ".")
					recordType := parts[len(parts)-1] + "s" // pluralize: brewer→brewers, recipe→recipes
					return fmt.Sprintf("https://alpha.arabica.social/%s/%s?owner=%s", recordType, sub.RKey, subHandle)
				}
			}
		}
		// Direct record (not an interaction)
		parts := strings.Split(parsed.Collection, ".")
		recordType := parts[len(parts)-1] + "s"
		return fmt.Sprintf("https://alpha.arabica.social/%s/%s?owner=%s", recordType, parsed.RKey, handle)

	case strings.HasPrefix(parsed.Collection, "blue.flashes"),
		strings.HasPrefix(parsed.Collection, "app.flashes"):
		return fmt.Sprintf("https://www.flashes.blue/%s", handle)

	case strings.HasPrefix(parsed.Collection, "fm.plyr"):
		return fmt.Sprintf("https://plyr.fm/%s", handle)

	case strings.HasPrefix(parsed.Collection, "fm.teal"):
		return fmt.Sprintf("https://teal.fm/%s", handle)

	// Zeens (formerly PhotoSky, whose app.photosky records it still reads).
	case strings.HasPrefix(parsed.Collection, "app.zeens."),
		strings.HasPrefix(parsed.Collection, "app.photosky."):
		return r.resolveZeens(ctx, parsed, handle)

	case strings.HasPrefix(parsed.Collection, "social.grain.photo"):
		return fmt.Sprintf("https://grain.social/profile/%s/photo/%s", parsed.DID, parsed.RKey)

	case strings.HasPrefix(parsed.Collection, "social.grain.gallery"):
		return fmt.Sprintf("https://grain.social/profile/%s/gallery/%s", parsed.DID, parsed.RKey)

	case strings.HasPrefix(parsed.Collection, "social.grain"):
		return fmt.Sprintf("https://grain.social/profile/%s", parsed.DID)

	default:
		// Look up app URL from catalog
		if appURL := r.matchCatalog(parsed.Collection); appURL != "" {
			return appURL
		}
		return fmt.Sprintf("https://bsky.app/profile/%s", handle)
	}
}

func (r *Resolver) resolveTangledIssue(ctx context.Context, parsed *ATURI, ownerHandle string) string {
	record := r.fetchRecord(ctx, parsed)
	if record == nil {
		return fmt.Sprintf("https://tangled.org/%s", ownerHandle)
	}

	repoURI := extractJSONString(record, "repo")
	if repoURI == "" {
		return fmt.Sprintf("https://tangled.org/%s", ownerHandle)
	}

	repoName := r.resolveTangledRepoName(ctx, repoURI)
	if repoName == "" {
		return fmt.Sprintf("https://tangled.org/%s", ownerHandle)
	}

	repoParsed, err := ParseATURI(repoURI)
	if err != nil {
		return fmt.Sprintf("https://tangled.org/%s", ownerHandle)
	}
	repoOwnerHandle := r.resolveHandle(ctx, repoParsed.DID)
	if repoOwnerHandle == "" {
		repoOwnerHandle = repoParsed.DID
	}

	// Tangled uses sequential issue numbers in URLs — use issueId if available
	if issueID := extractJSONNumber(record, "issueId"); issueID > 0 {
		return fmt.Sprintf("https://tangled.org/%s/%s/issues/%d", repoOwnerHandle, repoName, issueID)
	}
	return fmt.Sprintf("https://tangled.org/%s/%s/issues", repoOwnerHandle, repoName)
}

// tangledRepo reads a repo's manifest (in the repo's own DID): its owner's
// handle (or DID) and its name.
func (r *Resolver) tangledRepo(ctx context.Context, repoDID string) (owner, name string) {
	m := r.fetchRecord(ctx, &ATURI{DID: repoDID, Collection: "org.tangled.repo.manifest", RKey: "self"})
	if m == nil {
		return "", ""
	}
	ownerDID := extractJSONString(m, "declaration", "owner")
	name = extractJSONString(m, "declaration", "name")
	if ownerDID == "" {
		return "", name
	}
	if owner = r.resolveHandle(ctx, ownerDID); owner == "" {
		owner = ownerDID
	}
	return owner, name
}

// resolveZeens opens a Zeens record: a post at its page, an event (or an
// RSVP or comment on one) at the event's, a discussion in Groups. Likes on
// Zeens posts are Bluesky likes; they open here through their subject.
func (r *Resolver) resolveZeens(ctx context.Context, parsed *ATURI, handle string) string {
	name := parsed.Collection[strings.LastIndex(parsed.Collection, ".")+1:]
	switch name {
	case "post":
		return fmt.Sprintf("https://zeens.app/profile/%s/post/%s", handle, parsed.RKey)
	case "event":
		return fmt.Sprintf("https://zeens.app/events/%s/%s", handle, parsed.RKey)
	case "rsvp", "eventComment":
		if record := r.fetchRecord(ctx, parsed); record != nil {
			event := extractJSONString(record, "subject", "uri")
			if event == "" {
				event = extractJSONString(record, "event")
			}
			if e, err := ParseATURI(event); err == nil && strings.HasSuffix(e.Collection, ".event") {
				return r.ResolveDeepLink(ctx, event)
			}
		}
		return "https://zeens.app/events"
	}
	if strings.HasPrefix(name, "discussion") {
		return "https://zeens.app/groups"
	}
	return fmt.Sprintf("https://zeens.app/profile/%s", handle)
}

// resolveTangledStar is the starred repo's page: named by its own DID
// (subject.identity, subject.did) or, in older stars, its record's at-uri.
func (r *Resolver) resolveTangledStar(ctx context.Context, parsed *ATURI) string {
	rec := r.fetchRecord(ctx, parsed)
	if rec == nil {
		return ""
	}
	repo := extractJSONString(rec, "subject", "identity")
	if repo == "" {
		repo = extractJSONString(rec, "subject", "did")
	}
	if repo == "" {
		repo = extractJSONString(rec, "subject")
	}
	switch {
	case strings.HasPrefix(repo, "did:"):
		owner, name := r.tangledRepo(ctx, repo)
		if owner == "" || name == "" {
			return ""
		}
		return fmt.Sprintf("https://tangled.org/%s/%s", owner, name)
	case strings.HasPrefix(repo, "at://"):
		rp, err := ParseATURI(repo)
		if err != nil {
			return ""
		}
		name := r.resolveTangledRepoName(ctx, repo)
		owner := r.resolveHandle(ctx, rp.DID)
		if owner == "" || name == "" {
			return ""
		}
		return fmt.Sprintf("https://tangled.org/%s/%s", owner, name)
	}
	return ""
}

// resolveTangledTicket opens an issue of the newer model, whose record key
// is its number in the repo.
func (r *Resolver) resolveTangledTicket(ctx context.Context, parsed *ATURI) string {
	owner, name := r.tangledRepo(ctx, parsed.DID)
	switch {
	case owner == "":
		return "https://tangled.org"
	case name == "":
		return fmt.Sprintf("https://tangled.org/%s", owner)
	}
	return fmt.Sprintf("https://tangled.org/%s/%s/issues/%s", owner, name, url.PathEscape(parsed.RKey))
}

// markupText is a text field that is either a string or, in Tangled's newer
// records, an object holding it ({"$type": "org.tangled.markup...", "text"}).
func markupText(record map[string]interface{}, key string) string {
	if s := extractJSONString(record, key); s != "" {
		return s
	}
	return extractJSONString(record, key, "text")
}

func (r *Resolver) resolveTangledComment(ctx context.Context, parsed *ATURI, handle string) string {
	// Comments reference their issue or pull request: open that.
	record := r.fetchRecord(ctx, parsed)
	if record == nil {
		return fmt.Sprintf("https://tangled.org/%s", handle)
	}

	// What it's on: the issue or pull (repo.*.comment), or subject.uri
	// (feed.comment, which can also be on a string or snippet).
	parent := extractJSONString(record, "issue")
	if parent == "" {
		parent = extractJSONString(record, "pull")
	}
	if parent == "" {
		parent = extractJSONString(record, "subject", "uri")
	}
	if parent == "" {
		return fmt.Sprintf("https://tangled.org/%s", handle)
	}
	return r.ResolveDeepLink(ctx, parent)
}

func (r *Resolver) resolveTangledPR(ctx context.Context, parsed *ATURI, handle string) string {
	record := r.fetchRecord(ctx, parsed)
	if record == nil {
		return fmt.Sprintf("https://tangled.org/%s", handle)
	}

	repoURI := tangledPullRepo(record)
	if repoURI == "" {
		return fmt.Sprintf("https://tangled.org/%s", handle)
	}

	repoName := r.resolveTangledRepoName(ctx, repoURI)
	if repoName == "" {
		return fmt.Sprintf("https://tangled.org/%s", handle)
	}

	repoParsed, _ := ParseATURI(repoURI)
	repoOwnerHandle := r.resolveHandle(ctx, repoParsed.DID)
	if repoOwnerHandle == "" {
		repoOwnerHandle = repoParsed.DID
	}

	return fmt.Sprintf("https://tangled.org/%s/%s/pulls", repoOwnerHandle, repoName)
}

// tangledPullRepo is the at-uri of the repo a pull request is for: under
// target today (which may instead name the repo's own DID: no URI then), at
// the top level in older records.
func tangledPullRepo(record map[string]interface{}) string {
	for _, keys := range [][]string{{"target", "repo"}, {"repo"}} {
		if u := extractJSONString(record, keys...); strings.HasPrefix(u, "at://") {
			return u
		}
	}
	return ""
}

// tangledRepoName is a repo record's name: its name field, or in older
// records (which have none) its record key.
func tangledRepoName(record map[string]interface{}, rkey string) string {
	if name := extractJSONString(record, "name"); name != "" {
		return name
	}
	if isTID(rkey) {
		return ""
	}
	return rkey
}

// isTID says whether s looks like a TID record key.
func isTID(s string) bool {
	if len(s) != 13 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("234567abcdefghijklmnopqrstuvwxyz", c) {
			return false
		}
	}
	return true
}

func (r *Resolver) resolveTangledRepoName(ctx context.Context, repoURI string) string {
	// Cache key
	cacheKey := "repo_name:" + repoURI
	if name, err := r.rdb.Get(ctx, cacheKey).Result(); err == nil {
		return name
	}

	parsed, err := ParseATURI(repoURI)
	if err != nil {
		return ""
	}

	record := r.fetchRecord(ctx, parsed)
	if record == nil {
		return ""
	}

	name := tangledRepoName(record, parsed.RKey)
	if name != "" {
		// Cache for 24h
		r.cacheSet(ctx, cacheKey, name, 24*time.Hour)
	}
	return name
}

// FetchRecordText fetches the text content of an AT record (for notification previews).
func (r *Resolver) FetchRecordText(ctx context.Context, atURI string) string {
	text, _ := r.FetchRecordTextErr(ctx, atURI)
	return text
}

// FetchRecordTextErr is FetchRecordText that says when the record couldn't
// be fetched (every source failed or ran out of time), as opposed to gone
// or without text: then the text is missing, and worth trying again.
func (r *Resolver) FetchRecordTextErr(ctx context.Context, atURI string) (string, error) {
	parsed, err := ParseATURI(atURI)
	if err != nil {
		return "", nil
	}
	record, err := r.fetchRecordErr(ctx, parsed)
	if record == nil {
		return "", err
	}
	return r.recordText(ctx, parsed.Collection, record), nil
}

// FetchRecordErr fetches the record at atURI (Slingshot, then its PDS): nil
// and no error when it's gone, nil and an error when no source answered.
func (r *Resolver) FetchRecordErr(ctx context.Context, atURI string) (map[string]interface{}, error) {
	parsed, err := ParseATURI(atURI)
	if err != nil {
		return nil, nil
	}
	return r.fetchRecordErr(ctx, parsed)
}

// RecordText is FetchRecordText for a record already in hand (one that came
// with the event), so nothing is fetched for it.
func (r *Resolver) RecordText(ctx context.Context, collection string, raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var record map[string]interface{}
	if err := json.Unmarshal(raw, &record); err != nil {
		return ""
	}
	return r.recordText(ctx, collection, record)
}

// TextOf is RecordText for a record already decoded (one fetched for more
// than its text).
func (r *Resolver) TextOf(ctx context.Context, collection string, record map[string]interface{}) string {
	if record == nil {
		return ""
	}
	return r.recordText(ctx, collection, record)
}

func (r *Resolver) recordText(ctx context.Context, collection string, record map[string]interface{}) string {
	// App-specific rich previews
	if text := flatten(r.richPreview(ctx, collection, record)); text != "" {
		return truncate(text, 150)
	}

	// Generic fallback: try common text fields
	for _, key := range []string{"text", "title", "name", "description"} {
		if text := flatten(extractJSONString(record, key)); text != "" {
			return truncate(text, 120)
		}
	}
	return ""
}

// flatten makes a preview one line: line breaks and runs of spaces become
// one space. Apps show previews on a single line, so a post starting with
// blank lines showed nothing.
func flatten(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// richPreview returns a formatted preview string for known collection types.
func (r *Resolver) richPreview(ctx context.Context, collection string, record map[string]interface{}) string {
	switch {
	// Comments: their own words. Before issues and pulls, whose prefix
	// they share (a comment has no title).
	case collection == "sh.tangled.repo.issue.comment",
		collection == "sh.tangled.repo.pull.comment",
		collection == "sh.tangled.repo.comment", // older name
		collection == "sh.tangled.feed.comment", // newer: one kind for issues and pulls
		collection == "org.tangled.feed.comment":
		return markupText(record, "body")

	// An issue in the newer model: its title, then the start of what it
	// says.
	case collection == "org.tangled.track.ticket":
		title, body := markupText(record, "title"), markupText(record, "body")
		if title != "" && body != "" {
			return title + " — " + body
		}
		return title + body

	case collection == "fyi.unravel.frontpage.comment":
		return extractJSONString(record, "content")

	// Tangled: issues with title + repo name
	case strings.HasPrefix(collection, "sh.tangled.repo.issue"):
		title := extractJSONString(record, "title")
		if title == "" {
			return ""
		}
		repoName := ""
		if repoURI := extractJSONString(record, "repo"); repoURI != "" {
			repoName = r.resolveTangledRepoName(ctx, repoURI)
		}
		if repoName != "" {
			return fmt.Sprintf("%s — %s", repoName, title)
		}
		return title

	// Tangled: PRs with title + repo name
	case strings.HasPrefix(collection, "sh.tangled.repo.pull"):
		title := extractJSONString(record, "title")
		if title == "" {
			title = extractJSONString(record, "body")
		}
		repoName := ""
		if repoURI := tangledPullRepo(record); repoURI != "" {
			repoName = r.resolveTangledRepoName(ctx, repoURI)
		}
		if repoName != "" && title != "" {
			return fmt.Sprintf("%s — %s", repoName, title)
		}
		if title != "" {
			return title
		}
		if repoName != "" {
			return repoName
		}
		return ""

	// Tangled: stars — resolve the repo name
	case collection == "sh.tangled.feed.star":
		if subjectURI := extractJSONString(record, "subject"); subjectURI != "" {
			if name := r.resolveTangledRepoName(ctx, subjectURI); name != "" {
				return name
			}
		}
		return ""

	// Tangled: reactions — include the emoji
	case collection == "sh.tangled.feed.reaction":
		emoji := extractJSONString(record, "reaction")
		if emoji != "" {
			return emoji
		}
		return ""

	// Calendar events: name + date + location
	// An invite reads as the event it's to.
	case collection == "community.lexicon.calendar.unspecced.invite":
		if event := extractJSONString(record, "subject", "uri"); event != "" {
			return r.FetchRecordText(ctx, event)
		}
		return ""

	case strings.HasPrefix(collection, "community.lexicon.calendar.event"):
		name := extractJSONString(record, "name")
		if name == "" {
			return ""
		}
		preview := name
		if startsAt := extractJSONString(record, "startsAt"); startsAt != "" {
			if t, err := time.Parse(time.RFC3339, startsAt); err == nil {
				preview += fmt.Sprintf(" — %s", t.Format("Jan 2"))
			}
		}
		if locs, ok := record["locations"].([]interface{}); ok && len(locs) > 0 {
			if loc, ok := locs[0].(map[string]interface{}); ok {
				if locName, _ := loc["name"].(string); locName != "" {
					// Shorten long location names
					if len(locName) > 40 {
						locName = locName[:40] + "…"
					}
					preview += ", " + locName
				}
			}
		}
		return preview

	// Calendar RSVP: include status (going/interested) + resolve event name
	case strings.HasPrefix(collection, "community.lexicon.calendar.rsvp"):
		status := extractJSONString(record, "status")
		statusLabel := ""
		switch {
		case strings.HasSuffix(status, "#going"):
			statusLabel = "going"
		case strings.HasSuffix(status, "#interested"):
			statusLabel = "interested"
		case strings.HasSuffix(status, "#notgoing"), strings.HasSuffix(status, "#declined"):
			statusLabel = "not going"
		}

		// subject is a strongRef with uri+cid
		eventURI := extractJSONString(record, "subject", "uri")
		eventName := ""
		if eventURI != "" {
			eventName = r.FetchRecordText(ctx, eventURI)
		}

		if statusLabel != "" && eventName != "" {
			return statusLabel + " — " + eventName
		}
		if eventName != "" {
			return eventName
		}
		if statusLabel != "" {
			return statusLabel
		}
		return ""

	// Standard.site documents: title
	case collection == "site.standard.document":
		title := extractJSONString(record, "title")
		if title != "" {
			return title
		}
		return ""

	// Standard.site subscriptions: resolve publication name
	case collection == "site.standard.graph.subscription":
		if pubURI := extractJSONString(record, "publication"); pubURI != "" {
			return r.FetchRecordText(ctx, pubURI)
		}
		return ""

	// Standard.site comments
	case collection == "site.standard.comment":
		return extractJSONString(record, "text")

	// Grain comments
	case collection == "social.grain.comment":
		return extractJSONString(record, "text")

	// Grain photos/galleries/stories — used as subject text in "liked your photo" etc.
	case collection == "social.grain.photo":
		// Photos may have EXIF caption or description
		if desc := extractJSONString(record, "description"); desc != "" {
			return desc
		}
		return extractJSONString(record, "title")

	case collection == "social.grain.gallery":
		return extractJSONString(record, "title")

	case collection == "social.grain.story":
		return extractJSONString(record, "title")

	// Leaflet: recommend, comment, subscription — resolve the subject article's title
	case collection == "pub.leaflet.interactions.recommend":
		if subjectURI := extractJSONString(record, "subject"); subjectURI != "" {
			return r.FetchRecordText(ctx, subjectURI)
		}
		return ""

	// Their words; the post it's on comes as context.
	case collection == "pub.leaflet.comment":
		return extractJSONString(record, "plaintext")

	// A Leaflet reply is a post of its own, named in document: its words
	// are there.
	case collection == "pub.leaflet.interactions.reply":
		if doc := extractJSONString(record, "document"); doc != "" {
			if parsed, err := ParseATURI(doc); err == nil {
				if d := r.fetchRecord(ctx, parsed); d != nil {
					if body := media.DocumentText(d); body != "" {
						return body
					}
					return extractJSONString(d, "title")
				}
			}
		}
		return ""

	// A subscription names the publication (older ones, subject).
	case collection == "pub.leaflet.graph.subscription":
		pub := extractJSONString(record, "publication")
		if pub == "" {
			pub = extractJSONString(record, "subject")
		}
		if pub != "" {
			return r.FetchRecordText(ctx, pub)
		}
		return ""

	case collection == "site.standard.graph.recommend":
		if doc := extractJSONString(record, "document"); doc != "" {
			return r.FetchRecordText(ctx, doc)
		}
		return ""

	// Leaflet document — the content record that recommends/comments point to
	case collection == "pub.leaflet.document":
		return extractJSONString(record, "title")

	case collection == "pub.leaflet.publication", collection == "site.standard.publication",
		collection == "blog.pckt.publication":
		return extractJSONString(record, "name")

	// pckt notes: replies and comments are notes.
	case collection == "blog.pckt.mini.post":
		return extractJSONString(record, "text")

	case collection == LiveCollection:
		return extractJSONString(record, "title")

	case collection == StatusCollection:
		return StatusText(record)

	// Plyr/Teal: tracks and lists
	case collection == "fm.plyr.list" || collection == "fm.plyr.dev.list":
		return extractJSONString(record, "name")

	case collection == "fm.plyr.dev.track":
		title := extractJSONString(record, "title")
		artist := extractJSONString(record, "artist")
		if title != "" && artist != "" {
			return fmt.Sprintf("%s — %s", artist, title)
		}
		if title != "" {
			return title
		}
		return ""
	}

	return ""
}

// truncate cuts s to max characters, never inside one (bytes could split
// an emoji).
func truncate(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// fetchRecord fetches an AT record: from Slingshot first, then from the
// owner's PDS. Slingshot reads through to the PDS, so its "not found" is
// the PDS's answer and isn't asked again. While Slingshot's breaker is
// open its attempt fails at once and the PDS is asked directly.
func (r *Resolver) fetchRecord(ctx context.Context, parsed *ATURI) map[string]interface{} {
	v, _ := r.fetchRecordErr(ctx, parsed)
	return v
}

// fetchRecordErr fetches a record: nil and no error when it's gone or never
// existed, nil and the last error when no source answered.
func (r *Resolver) fetchRecordErr(ctx context.Context, parsed *ATURI) (map[string]interface{}, error) {
	q := url.Values{"repo": {parsed.DID}, "collection": {parsed.Collection}, "rkey": {parsed.RKey}}.Encode()
	var value map[string]interface{}
	get := func(ctx context.Context, service, base string) error {
		var result struct {
			Value map[string]interface{} `json:"value"`
		}
		err := r.sc.GetJSON(ctx, service, strings.TrimRight(base, "/")+"/xrpc/com.atproto.repo.getRecord?"+q, &result)
		// Gone, or never existed: stop here. From Slingshot only atproto's
		// RecordNotFound says so; a bare 404 there is a wrong route (a
		// misconfigured SLINGSHOT_URL), so the PDS is still asked.
		final := svc.IsNotFound(err)
		if service == svc.Slingshot {
			final = svc.IsRecordNotFound(err)
			if !final && isStatus(err, http.StatusNotFound) {
				slingshot404.Do(func() {
					log.Printf("⚠️ slingshot: 404 for getRecord at %s; is SLINGSHOT_URL right? Falling back to PDSes.", r.SlingshotURL)
				})
			}
		}
		if final {
			return nil
		}
		if err == nil {
			value = result.Value
		}
		return err
	}
	err := svc.First(ctx,
		func(ctx context.Context) error {
			if r.SlingshotURL == "" {
				return errNoSlingshot
			}
			return get(ctx, svc.Slingshot, r.SlingshotURL)
		},
		func(ctx context.Context) error {
			pds := r.resolvePDS(ctx, parsed.DID)
			if pds == "" {
				return errNoPDS
			}
			return get(ctx, svc.PDS, pds)
		},
	)
	return value, err
}

// slingshot404 logs a misconfigured Slingshot once, not on every lookup.
var slingshot404 sync.Once

func isStatus(err error, code int) bool {
	var se *svc.StatusError
	return errors.As(err, &se) && se.Code == code
}

var (
	errNoSlingshot = errors.New("no Slingshot configured")
	errNoPDS       = errors.New("PDS unknown")
)

// miniDoc is Slingshot's summary of an identity: the handle (checked both
// ways) and the PDS.
type miniDoc struct {
	DID    string `json:"did"`
	Handle string `json:"handle"`
	PDS    string `json:"pds"`
}

// slingshotIdentity resolves a DID through Slingshot and caches what it
// learns: the PDS and the handle.
func (r *Resolver) slingshotIdentity(ctx context.Context, did string) (*miniDoc, error) {
	if r.SlingshotURL == "" {
		return nil, errNoSlingshot
	}
	var doc miniDoc
	u := strings.TrimRight(r.SlingshotURL, "/") + "/xrpc/com.bad-example.identity.resolveMiniDoc?" + url.Values{"identifier": {did}}.Encode()
	if err := r.sc.GetJSON(ctx, svc.Slingshot, u, &doc); err != nil {
		return nil, err
	}
	if doc.DID != did || !strings.HasPrefix(doc.PDS, "https://") {
		return nil, fmt.Errorf("slingshot: unusable identity for %s", did)
	}
	r.cachePDS(ctx, did, doc.PDS)
	if validHandle(doc.Handle) {
		r.cacheSet(ctx, "handle:"+did, doc.Handle, 4*time.Hour)
	}
	return &doc, nil
}

// validHandle rules out the placeholder for a handle that doesn't verify.
func validHandle(h string) bool { return h != "" && h != "handle.invalid" }

func (r *Resolver) cachePDS(ctx context.Context, did, pds string) {
	r.pdsMu.Lock()
	r.pdsCache[did] = pds
	r.pdsMu.Unlock()
	r.cacheSet(ctx, "pds:"+did, pds, 24*time.Hour)
}

// PDS returns the PDS endpoint for a DID, or "" when it can't be resolved.
func (r *Resolver) PDS(ctx context.Context, did string) string { return r.resolvePDS(ctx, did) }

// resolvePDS finds the PDS endpoint for a DID.
func (r *Resolver) resolvePDS(ctx context.Context, did string) string {
	r.pdsMu.RLock()
	if pds, ok := r.pdsCache[did]; ok {
		r.pdsMu.RUnlock()
		return pds
	}
	r.pdsMu.RUnlock()

	// Check Redis cache
	cacheKey := "pds:" + did
	if pds, err := r.rdb.Get(ctx, cacheKey).Result(); err == nil {
		r.pdsMu.Lock()
		r.pdsCache[did] = pds
		r.pdsMu.Unlock()
		return pds
	}

	var found string
	svc.First(ctx,
		func(ctx context.Context) error {
			doc, err := r.slingshotIdentity(ctx, did)
			if err == nil {
				found = doc.PDS
			}
			return err
		},
		func(ctx context.Context) error {
			found = r.pdsFromDIDDoc(ctx, did)
			if found == "" {
				return errNoPDS
			}
			return nil
		},
	)
	return found
}

// pdsFromDIDDoc reads the PDS from the DID document itself: PLC, or the
// domain of a did:web.
func (r *Resolver) pdsFromDIDDoc(ctx context.Context, did string) string {
	var docURL string
	if strings.HasPrefix(did, "did:plc:") {
		docURL = fmt.Sprintf("%s/%s", r.plcURL, did)
	} else if strings.HasPrefix(did, "did:web:") {
		domain := strings.TrimPrefix(did, "did:web:")
		domain = strings.ReplaceAll(domain, ":", "/")
		docURL = fmt.Sprintf("https://%s/.well-known/did.json", domain)
	} else {
		return ""
	}

	var doc struct {
		Service []struct {
			ID              string `json:"id"`
			Type            string `json:"type"`
			ServiceEndpoint string `json:"serviceEndpoint"`
		} `json:"service"`
	}
	service := svc.PLC
	if strings.HasPrefix(did, "did:web:") {
		service = svc.DIDWeb
	}
	if err := r.sc.GetJSON(ctx, service, docURL, &doc); err != nil {
		return ""
	}

	for _, entry := range doc.Service {
		if entry.Type == "AtprotoPersonalDataServer" {
			r.cachePDS(ctx, did, entry.ServiceEndpoint)
			return entry.ServiceEndpoint
		}
	}

	return ""
}

// resolveHandle resolves a DID to a handle: Slingshot first (which checks
// the handle both ways), then Bluesky's API.
func (r *Resolver) resolveHandle(ctx context.Context, did string) string {
	cacheKey := "handle:" + did
	if handle, err := r.rdb.Get(ctx, cacheKey).Result(); err == nil {
		return handle
	}

	var handle string
	svc.First(ctx,
		func(ctx context.Context) error {
			doc, err := r.slingshotIdentity(ctx, did)
			if err != nil {
				return err
			}
			if !validHandle(doc.Handle) {
				return errors.New("no valid handle")
			}
			handle = doc.Handle
			return nil
		},
		func(ctx context.Context) error {
			u := "https://public.api.bsky.app/xrpc/app.bsky.actor.getProfile?" + url.Values{"actor": {did}}.Encode()
			var result struct {
				Handle string `json:"handle"`
			}
			if err := r.sc.GetJSON(ctx, svc.AppView, u, &result); err != nil {
				return err
			}
			if !validHandle(result.Handle) {
				return errors.New("no valid handle")
			}
			handle = result.Handle
			r.cacheSet(ctx, cacheKey, handle, 4*time.Hour)
			return nil
		},
	)
	return handle
}

// cacheSet writes a looked-up value outside the caller's budget, so a
// lookup that finished just inside it isn't lost.
func (r *Resolver) cacheSet(ctx context.Context, key, value string, ttl time.Duration) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	r.rdb.Set(wctx, key, value, ttl)
}

// extractJSONString extracts a nested string value from a map.
// e.g., extractJSONString(record, "subject", "uri") gets record["subject"]["uri"]
func extractJSONString(m map[string]interface{}, keys ...string) string {
	var current interface{} = m
	for _, key := range keys {
		obj, ok := current.(map[string]interface{})
		if !ok {
			return ""
		}
		current = obj[key]
	}
	s, _ := current.(string)
	return s
}

// extractEventWebURL pulls the first https:// URI from a calendar event's uris array.
func extractEventWebURL(record map[string]interface{}) string {
	uris, ok := record["uris"].([]interface{})
	if !ok || len(uris) == 0 {
		return ""
	}
	for _, u := range uris {
		entry, ok := u.(map[string]interface{})
		if !ok {
			continue
		}
		if uri, _ := entry["uri"].(string); strings.HasPrefix(uri, "https://") {
			return uri
		}
	}
	return ""
}

// extractJSONNumber extracts an integer value from a map (JSON numbers are float64).
func extractJSONNumber(m map[string]interface{}, key string) int {
	v, ok := m[key]
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}

// LiveCollection is Stream.place's record of a stream, made when it starts.
const LiveCollection = "place.stream.livestream"

// StatusCollection is status.zzstoatzz.io's record: an emoji and a line.
const StatusCollection = "io.zzstoatzz.status.record"

// StatusText is a status as a line: its emoji, then its words. A custom
// emoji ("custom:bufo-vibe-dance") is a picture, shown in the details; it
// stands as words only when there are none.
func StatusText(record map[string]interface{}) string {
	emoji := extractJSONString(record, "emoji")
	text := strings.TrimSpace(extractJSONString(record, "text"))
	if name, ok := strings.CutPrefix(emoji, "custom:"); ok {
		if text != "" {
			return text
		}
		name = name[strings.LastIndex(name, "/")+1:]
		return strings.ReplaceAll(name, "-", " ")
	}
	return strings.TrimSpace(emoji + " " + text)
}

// StatusEmojiImage is the picture for a custom status emoji, "" for a
// plain one. find-bufo.com serves the ones status.zzstoatzz.io offers.
func StatusEmojiImage(emoji string) string {
	name, ok := strings.CutPrefix(emoji, "custom:")
	if !ok || name == "" {
		return ""
	}
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "https://find-bufo.com/e/" + strings.Join(parts, "/") + ".png"
}
