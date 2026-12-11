package registry

import (
	"encoding/json"
	"net/url"
	"os"
	"strings"
)

// AppCatalog contains the known ATProto app catalog with categories.
// Auto-generated from atproto.brussels/apps-data.json with manual overrides for collection prefixes.

type AppCategory string

const (
	CategorySocial         AppCategory = "Social"
	CategoryClient         AppCategory = "Client"
	CategoryChat           AppCategory = "Chat"
	CategoryMessaging      AppCategory = "Messaging"
	CategoryCommunities    AppCategory = "Communities"
	CategoryBlog           AppCategory = "Blog"
	CategoryPublishing     AppCategory = "Publishing"
	CategoryCode           AppCategory = "Code"
	CategoryDeveloperTools AppCategory = "Developer Tools"
	CategoryDeveloper      AppCategory = "Developer"
	CategoryEvents         AppCategory = "Events"
	CategoryMedia          AppCategory = "Media"
	CategoryPhotos         AppCategory = "Photos"
	CategoryVideo          AppCategory = "Video"
	CategoryAudio          AppCategory = "Audio"
	CategoryGaming         AppCategory = "Games"
	CategoryNews           AppCategory = "News"
	CategoryReviews        AppCategory = "Reviews"
	CategoryFood           AppCategory = "Food"
	CategoryTools          AppCategory = "Tools"
	CategoryHosting        AppCategory = "Hosting"
	CategoryLinks          AppCategory = "Links"
	CategoryIdentity       AppCategory = "Identity"
	CategoryAnalytics      AppCategory = "Analytics"
	CategoryMarketplace    AppCategory = "Marketplace"
	CategoryJobs           AppCategory = "Jobs"
	CategoryBookmarks      AppCategory = "Bookmarks"
	CategoryFeeds          AppCategory = "Feeds"
	CategorySupport        AppCategory = "Support"
	CategoryOther          AppCategory = "Other"
)

type CatalogApp struct {
	CollectionPrefix string `json:"collectionPrefix"`
	// ExtraPrefixes are other namespaces the same app writes (Tangled moving
	// to org.tangled). Records under them belong to this app: one entry in
	// lists, one on/off setting, keyed by CollectionPrefix.
	ExtraPrefixes []string    `json:"extraPrefixes,omitempty"`
	AppName       string      `json:"appName"`
	AppURL        string      `json:"appUrl"`
	Category      AppCategory `json:"category"`
	Description   string      `json:"description,omitempty"`
	FaviconURL    string      `json:"faviconUrl,omitempty"`
	// AlternativeFor marks this app as an alternative client for another collection prefix.
	// e.g., Graysky is an alternative for "app.bsky"
	AlternativeFor string `json:"alternativeFor,omitempty"`
	// SpacedustSources lists the "collection:field" pairs Spacedust needs to deliver
	// notifications for this app. Omit for apps with no interactive notification model.
	SpacedustSources []string `json:"spacedustSources,omitempty"`
	// DefaultOff: no notifications until the person switches the app on
	// (or adds it to their apps). For apps that tell you about others'
	// activity, not yours (statuses from everyone you follow).
	DefaultOff bool `json:"defaultOff,omitempty"`
	// Kinds names the notification a source makes when the collection's
	// name doesn't say it ("blog.pckt.mini.post:subject" is a comment,
	// "...:reply.parent.uri" a reply): source → type ("comment", "mention").
	// Sources without one are typed by their collection name.
	Kinds map[string]string `json:"kinds,omitempty"`
	// AliasSources are "collection:path" pairs in a user's own records whose
	// value is another DID they own: Tangled repos have their own DIDs,
	// declared in sh.tangled.repo (repoDid). Records naming such a DID
	// notify its owner. See internal/aliases.
	AliasSources []string `json:"aliasSources,omitempty"`
	// MediaVia says where a collection's media is when its records hold
	// none: "source collection:path>field", records linking to it at
	// source, each naming the media record in field (a Grain gallery's
	// items name its photos). See internal/media.
	MediaVia map[string]string `json:"mediaVia,omitempty"`
	// PushConnector is set for apps whose notifications can't be read from the
	// firehose (e.g. private data in permissioned spaces) but which deliver Web
	// Push to an endpoint the user registers. Courier registers its own
	// endpoint and relays what the app sends.
	PushConnector *PushConnector `json:"pushConnector,omitempty"`
}

// PushConnector describes how to subscribe to an app's Web Push notifications
// on a user's behalf and how to read the pushes it sends.
type PushConnector struct {
	// PermissionSet is the OAuth permission set the user grants Courier,
	// requested as include:<PermissionSet>?aud=<Service>.
	PermissionSet string `json:"permissionSet"`
	// Service is the atproto-proxy target for Register/Unregister,
	// e.g. "did:web:api.colibri.social#colibri_notifs".
	Service    string `json:"service"`
	Register   string `json:"register"`             // procedure NSID, called with provider=webpush
	Unregister string `json:"unregister,omitempty"` // procedure NSID
	Platform   string `json:"platform,omitempty"`   // platform value sent with Register; default "web"
	// SenderKey optionally pins the app's VAPID public key. When empty, the
	// first verified push to a subscription pins it.
	SenderKey string `json:"senderKey,omitempty"`
	// Fields maps Courier notification fields to dotted JSON paths in the
	// decrypted push, e.g. "data.authorName".
	Fields PushFieldMap `json:"fields"`
	// DeepLinkRewrite turns an app-scheme deep link into a web URL by
	// replacing the From prefix with To.
	DeepLinkRewrite *PrefixRewrite `json:"deepLinkRewrite,omitempty"`
}

type PushFieldMap struct {
	Kind         string `json:"kind"` // mapped to a notification type by keyword ("mention", "reply", …)
	Body         string `json:"body"` // message text
	ID           string `json:"id"`   // stable identifier, used for dedup and as the notification URI
	AuthorDID    string `json:"authorDid"`
	AuthorName   string `json:"authorName"`
	AuthorAvatar string `json:"authorAvatar"`
	DeepLink     string `json:"deepLink"`
}

type PrefixRewrite struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// CatalogPushConnector returns the catalog app with the given collection
// prefix if it has a push connector.
func CatalogPushConnector(collectionPrefix string) (*CatalogApp, bool) {
	apps := CatalogAll()
	for i := range apps {
		if apps[i].CollectionPrefix == collectionPrefix && apps[i].PushConnector != nil {
			return &apps[i], true
		}
	}
	return nil, false
}

// LoadCatalogFromFile loads the app catalog from a JSON file.
func LoadCatalogFromFile(path string) ([]CatalogApp, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var apps []CatalogApp
	if err := json.Unmarshal(data, &apps); err != nil {
		return nil, err
	}
	return apps, nil
}

// DefaultCatalog returns a minimal built-in catalog as fallback when JSON file is unavailable.
func DefaultCatalog() []CatalogApp {
	return []CatalogApp{
		{CollectionPrefix: "app.bsky", AppName: "Bluesky", AppURL: "https://bsky.app", Category: CategorySocial, Description: "Social networking"},
		{CollectionPrefix: "sh.tangled", AppName: "Tangled", AppURL: "https://tangled.org", Category: CategoryDeveloperTools, Description: "Code collaboration"},
		{CollectionPrefix: "community.lexicon.calendar", AppName: "atmo.rsvp", AppURL: "https://atmo.rsvp", Category: CategoryEvents, Description: "Events & RSVPs"},
		{CollectionPrefix: "com.whtwnd", AppName: "WhiteWind", AppURL: "https://whtwnd.com", Category: CategoryPublishing, Description: "Blogging"},
		{CollectionPrefix: "fyi.unravel.frontpage", AppName: "Frontpage", AppURL: "https://frontpage.fyi", Category: CategoryNews, Description: "Link aggregator"},
		{CollectionPrefix: "events.smokesignal", AppName: "Smoke Signal", AppURL: "https://smokesignal.events", Category: CategoryEvents, Description: "Events"},
		{CollectionPrefix: "app.protoimsg.chat", AppName: "ProtoIMSG", AppURL: "https://protoimsg.app", Category: CategoryMessaging, Description: "Messaging"},
		{CollectionPrefix: "space.roomy", AppName: "Roomy", AppURL: "https://roomy.space", Category: CategoryCommunities, Description: "Chat spaces"},
		{CollectionPrefix: "pub.leaflet", AppName: "Leaflet", AppURL: "https://leaflet.pub", Category: CategoryPublishing, Description: "Publishing"},
		{CollectionPrefix: "blog.pckt", AppName: "pckt", AppURL: "https://pckt.blog", Category: CategoryPublishing, Description: "Blogging"},
	}
}

var loadedCatalog []CatalogApp

// SetCatalog sets the in-memory catalog (called once at startup).
func SetCatalog(apps []CatalogApp) {
	loadedCatalog = apps
}

// CatalogAll returns the loaded catalog, falling back to the built-in default.
func CatalogAll() []CatalogApp {
	if len(loadedCatalog) > 0 {
		return loadedCatalog
	}
	return DefaultCatalog()
}

// Prefixes are every namespace the app writes: its own, then any extra.
func (a CatalogApp) Prefixes() []string {
	return append([]string{a.CollectionPrefix}, a.ExtraPrefixes...)
}

// CatalogByCollection returns a map of collection prefix → CatalogApp for fast
// lookup. An app's extra prefixes map to it too, unless another app has that
// prefix as its own.
func CatalogByCollection() map[string]CatalogApp {
	catalog := CatalogAll()
	m := make(map[string]CatalogApp, len(catalog))
	// An app owns its prefix over an alternative client listed under the
	// same one (SkyFeed under app.bsky), whatever the file's order.
	for _, app := range catalog {
		if app.AlternativeFor == "" {
			m[app.CollectionPrefix] = app
		}
	}
	for _, app := range catalog {
		if _, taken := m[app.CollectionPrefix]; !taken {
			m[app.CollectionPrefix] = app
		}
	}
	for _, app := range catalog {
		for _, p := range app.ExtraPrefixes {
			if _, taken := m[p]; !taken {
				m[p] = app
			}
		}
	}
	return m
}

// AppHost is the host of an app's URL, which identifies its icon.
func AppHost(app *CatalogApp) string {
	u, err := url.Parse(app.AppURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

// CatalogByHost finds the catalog app whose URL has the given host.
func CatalogByHost(host string) (*CatalogApp, bool) {
	host = strings.ToLower(host)
	for _, app := range CatalogAll() {
		if AppHost(&app) == host {
			a := app
			return &a, true
		}
	}
	return nil, false
}

// NotificationSources returns every "collection:path" source in the catalog:
// the fields of an app's records that point at the person they're for. The
// firehose classifier matches all of them.
func NotificationSources() []string {
	seen := make(map[string]bool)
	var out []string
	for _, app := range CatalogAll() {
		for _, src := range app.SpacedustSources {
			if !seen[src] {
				seen[src] = true
				out = append(out, src)
			}
		}
	}
	return out
}

// SourceKinds returns every app's kinds: source → notification type.
func SourceKinds() map[string]string {
	out := map[string]string{}
	for _, app := range CatalogAll() {
		for src, kind := range app.Kinds {
			out[src] = kind
		}
	}
	return out
}

// SpacedustSources is NotificationSources without those keyed by record key
// ("collection:$rkey"): Spacedust and Constellation only see links inside a
// record, so those come from the firehose alone. Used for the Spacedust
// subscription and catch-up.
func SpacedustSources() []string {
	var out []string
	for _, src := range NotificationSources() {
		if !strings.HasSuffix(src, ":$rkey") {
			out = append(out, src)
		}
	}
	return out
}

// MediaVia returns every app's mediaVia, by collection.
func MediaVia() map[string]string {
	out := map[string]string{}
	for _, app := range CatalogAll() {
		for col, via := range app.MediaVia {
			out[col] = via
		}
	}
	return out
}

// AliasSources returns every app's alias sources.
func AliasSources() []string {
	var out []string
	for _, app := range CatalogAll() {
		out = append(out, app.AliasSources...)
	}
	return out
}

// NonBskyNotificationCollections returns the collection NSIDs (without field path)
// for non-Bluesky apps that have SpacedustSources defined. Used for Jetstream fallback.
func NonBskyNotificationCollections() []string {
	seen := make(map[string]bool)
	var out []string
	for _, app := range CatalogAll() {
		if strings.HasPrefix(app.CollectionPrefix, "app.bsky") {
			continue
		}
		for _, src := range app.SpacedustSources {
			col := src
			if i := strings.Index(src, ":"); i >= 0 {
				col = src[:i]
			}
			if !seen[col] {
				seen[col] = true
				out = append(out, col)
			}
		}
	}
	return out
}

// MatchApp finds the best matching app for a collection name.
func MatchApp(collection string, catalog map[string]CatalogApp) *CatalogApp {
	bestLen := 0
	var best *CatalogApp
	for prefix, app := range catalog {
		if len(prefix) > bestLen && len(collection) >= len(prefix) && collection[:len(prefix)] == prefix {
			a := app
			best = &a
			bestLen = len(prefix)
		}
	}
	return best
}

// MatchAppBySite is the app whose site a page lives on: site's host is the
// app's own (pckt.blog) or under it (grisha.pckt.blog), "www." aside. For a
// record that names no app (standard.site's, written by several), found
// through something it points at that has a url. Alternative clients are
// skipped: a page lives on the app itself.
func MatchAppBySite(site string) *CatalogApp {
	host := siteHost(site)
	if host == "" {
		return nil
	}
	for _, app := range CatalogAll() {
		appHost := siteHost(app.AppURL)
		if app.AlternativeFor != "" || appHost == "" {
			continue
		}
		if host == appHost || strings.HasSuffix(host, "."+appHost) {
			a := app
			return &a
		}
	}
	return nil
}

func siteHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}
