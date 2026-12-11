package push

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"firebase.google.com/go/v4/messaging"
	"github.com/sideshow/apns2"
	"github.com/sideshow/apns2/payload"
	"github.com/sideshow/apns2/token"
)

type Notification struct {
	Title    string
	Body     string
	Token    string
	Platform string // "ios", "android" (FCM) or "unifiedpush" (Token is the endpoint URL)
	Data     map[string]string
	// WebPushKeys are required when Platform is "unifiedpush".
	WebPushKeys *WebPushKeys
	Category    string // notification category for iOS / channel for Android
	// Check makes a check push: nothing is shown; it only finds out
	// whether the token still works (the push service answers at once).
	// iOS gets a background push. Android gets a quiet data push when
	// CheckDelivers (the app ignores it, after re-reporting its settings),
	// else FCM only validates it (a dry run) and nothing reaches the
	// phone: older apps would show it.
	Check         bool
	CheckDelivers bool
}

// DataCheck marks a check push for the apps.
const DataCheck = "check"

type Result struct {
	Token    string
	Success  bool
	BadToken bool
	// ValidatedOnly: a check push FCM validated without delivering (a dry
	// run). Not proof the app is still installed, so not a Success.
	ValidatedOnly bool
	Err           error
}

type APNsConfig struct {
	KeyPath  string // path to .p8 file (local dev)
	KeyData  string // raw .p8 key content (for env var / Fly deployment)
	KeyID    string
	TeamID   string
	BundleID string
	Sandbox  bool // use sandbox/development endpoint
}

type Dispatcher struct {
	apnsClient *apns2.Client
	// apnsOther talks to the other APNs host (sandbox when apnsClient is
	// production, and the reverse). A token says nothing about which host
	// issued it, and a phone can move between a development build and
	// TestFlight, so a token one host rejects is tried once on the other.
	apnsOther *apns2.Client
	// apnsMoved holds the tokens only apnsOther accepts.
	apnsMoved   sync.Map
	fcmClient   *messaging.Client
	webPush     *WebPushConfig
	webPushHTTP *http.Client
	bundleID    string
	jobs        chan job
	// webJobs feeds separate workers, so slow or unresponsive push servers
	// (whose URLs users choose) can't hold up APNs and FCM delivery.
	webJobs chan job
	wg      sync.WaitGroup
}

// webPushWorkers is the number of concurrent Web Push sends.
const webPushWorkers = 8

type job struct {
	notif    *Notification
	resultCh chan<- *Result
}

func NewDispatcher(apnsCfg *APNsConfig, fcmClient *messaging.Client, webPushCfg *WebPushConfig, workers int) (*Dispatcher, error) {
	d := &Dispatcher{
		fcmClient: fcmClient,
		webPush:   webPushCfg,
		jobs:      make(chan job, 1000),
	}
	if webPushCfg != nil {
		d.webPushHTTP = newWebPushHTTPClient()
		d.webJobs = make(chan job, 500)
	}

	if apnsCfg != nil {
		var authKey *ecdsa.PrivateKey
		var err error
		if apnsCfg.KeyData != "" {
			authKey, err = token.AuthKeyFromBytes([]byte(apnsCfg.KeyData))
		} else {
			authKey, err = token.AuthKeyFromFile(apnsCfg.KeyPath)
		}
		if err != nil {
			return nil, fmt.Errorf("apns auth key: %w", err)
		}
		tok := &token.Token{
			AuthKey: authKey,
			KeyID:   apnsCfg.KeyID,
			TeamID:  apnsCfg.TeamID,
		}
		if apnsCfg.Sandbox {
			d.apnsClient = apns2.NewTokenClient(tok).Development()
			d.apnsOther = apns2.NewTokenClient(tok).Production()
		} else {
			d.apnsClient = apns2.NewTokenClient(tok).Production()
			d.apnsOther = apns2.NewTokenClient(tok).Development()
		}
		d.bundleID = apnsCfg.BundleID
	}

	for i := 0; i < workers; i++ {
		d.wg.Add(1)
		go d.worker(d.jobs)
	}
	if d.webJobs != nil {
		for i := 0; i < webPushWorkers; i++ {
			d.wg.Add(1)
			go d.worker(d.webJobs)
		}
	}

	return d, nil
}

func (d *Dispatcher) worker(jobs <-chan job) {
	defer d.wg.Done()
	for j := range jobs {
		var result *Result
		switch j.notif.Platform {
		case "ios":
			result = d.sendAPNs(fitNativePayload(j.notif))
		case "android":
			result = d.sendFCM(fitNativePayload(j.notif))
		case PlatformUnifiedPush:
			result = d.sendWebPush(j.notif)
		default:
			result = &Result{Token: j.notif.Token, Err: fmt.Errorf("unknown platform: %s", j.notif.Platform)}
		}
		if j.resultCh != nil {
			j.resultCh <- result
		}
	}
}

func (d *Dispatcher) Send(notif *Notification) *Result {
	ch := make(chan *Result, 1)
	d.enqueue(job{notif: notif, resultCh: ch})
	return <-ch
}

func (d *Dispatcher) SendAsync(notif *Notification, resultCh chan<- *Result) {
	d.enqueue(job{notif: notif, resultCh: resultCh})
}

func (d *Dispatcher) enqueue(j job) {
	if j.notif.Platform != PlatformUnifiedPush || d.webJobs == nil {
		d.jobs <- j
		return
	}
	// Never block the caller on Web Push: if its queue is full (push servers
	// are slow), drop the message rather than stall everyone's delivery.
	select {
	case d.webJobs <- j:
	default:
		if j.resultCh != nil {
			j.resultCh <- &Result{Token: j.notif.Token, Err: fmt.Errorf("webpush: queue full, dropped")}
		}
	}
}

// UnifiedPushEnabled reports whether the server can deliver to UnifiedPush endpoints.
func (d *Dispatcher) UnifiedPushEnabled() bool { return d != nil && d.webPush != nil }

// VAPIDPublicKey returns the key clients pass to their distributor, or "" when
// UnifiedPush is not configured.
func (d *Dispatcher) VAPIDPublicKey() string {
	if !d.UnifiedPushEnabled() {
		return ""
	}
	return d.webPush.VAPIDPublicKey
}

func (d *Dispatcher) Close() {
	close(d.jobs)
	if d.webJobs != nil {
		close(d.webJobs)
	}
	d.wg.Wait()
}

// Push data keys the dispatcher reads as delivery hints, besides passing
// them on to the app.
const (
	// DataThread groups notifications about the same thing (all the likes
	// on one post) into one stack.
	DataThread = "thread"
	// DataQuiet set to "1" marks a notification that only says someone
	// noticed you (a like, a follow): it arrives without sound and without
	// lighting the screen.
	DataQuiet = "quiet"
	// DataGroup names a push that later ones replace on the phone (a
	// thread's first reply, then its summary): APNs' collapse id, Web
	// Push's topic, and the Android app's notification id. At most 32
	// characters of [A-Za-z0-9_-].
	DataGroup = "group"
	// DataDetails is a signed link to the notification's details, for the
	// expanded view; the first thing dropped when a push runs long.
	DataDetails = "details"
	// DataImage is a picture standing for the notification, shown where
	// the app's icon would be: a status's custom emoji (a bufo).
	DataImage = "image"
)

func (d *Dispatcher) sendAPNs(notif *Notification) *Result {
	if d.apnsClient == nil {
		return &Result{Token: notif.Token, Err: fmt.Errorf("APNs not configured")}
	}
	if notif.Check {
		// Background, low priority, no alert: shown by no app version.
		return d.pushAPNs(notif, &apns2.Notification{
			DeviceToken: notif.Token,
			Topic:       d.bundleID,
			Payload:     payload.NewPayload().ContentAvailable().Custom(DataCheck, "1"),
			PushType:    apns2.PushTypeBackground,
			Priority:    apns2.PriorityLow,
		})
	}

	p := payload.NewPayload().
		AlertTitle(notif.Title).
		AlertBody(notif.Body).
		MutableContent()
	if notif.Data[DataQuiet] == "1" {
		p.InterruptionLevel(payload.InterruptionLevelPassive)
	} else {
		p.Sound("default")
	}
	if thread := notif.Data[DataThread]; thread != "" {
		p.ThreadID(thread)
	}

	if notif.Category != "" {
		p.Category(notif.Category)
	}
	for k, v := range notif.Data {
		p.Custom(k, v)
	}

	n := &apns2.Notification{
		DeviceToken: notif.Token,
		Topic:       d.bundleID,
		Payload:     p,
		CollapseID:  notif.Data[DataGroup],
	}
	return d.pushAPNs(notif, n)
}

// pushAPNs sends n, trying the other APNs host once for a token this one
// doesn't know.
func (d *Dispatcher) pushAPNs(notif *Notification, n *apns2.Notification) *Result {
	client, other := d.apnsClient, d.apnsOther
	_, moved := d.apnsMoved.Load(notif.Token)
	if moved {
		client, other = other, client
	}
	resp, err := client.Push(n)
	if err != nil {
		return &Result{Token: notif.Token, Err: err}
	}
	if resp.StatusCode != 200 && resp.Reason == apns2.ReasonBadDeviceToken && other != nil {
		// Possibly a token from the other host: try it there once.
		if alt, altErr := other.Push(n); altErr == nil && (alt.StatusCode == 200 || alt.Reason != apns2.ReasonBadDeviceToken) {
			if moved {
				d.apnsMoved.Delete(notif.Token)
			} else {
				d.apnsMoved.Store(notif.Token, struct{}{})
			}
			log.Printf("apns: token %s… belongs to the other APNs host", TokenPrefix(notif.Token))
			resp = alt
		}
	}

	if resp.StatusCode != 200 {
		badToken := resp.Reason == apns2.ReasonBadDeviceToken ||
			resp.Reason == apns2.ReasonUnregistered ||
			resp.Reason == apns2.ReasonExpiredToken
		log.Printf("apns: token %s… status %d reason %s", TokenPrefix(notif.Token), resp.StatusCode, resp.Reason)
		return &Result{Token: notif.Token, BadToken: badToken, Err: fmt.Errorf("apns: %s", resp.Reason)}
	}

	return &Result{Token: notif.Token, Success: true}
}

func androidChannelID(category string) string {
	switch category {
	case "like":
		return "likes"
	case "reply", "comment", "thread":
		return "replies"
	case "follow":
		return "follows"
	case "repost":
		return "reposts"
	case "mention":
		return "mentions"
	case "quote":
		return "quotes"
	default:
		return "other"
	}
}

func (d *Dispatcher) sendFCM(notif *Notification) *Result {
	if d.fcmClient == nil {
		return &Result{Token: notif.Token, Err: fmt.Errorf("FCM not configured")}
	}

	if notif.Check {
		msg := &messaging.Message{
			Token:   notif.Token,
			Data:    map[string]string{DataCheck: "1"},
			Android: &messaging.AndroidConfig{Priority: "normal"},
		}
		var err error
		if notif.CheckDelivers {
			_, err = d.fcmClient.Send(context.Background(), msg)
		} else {
			_, err = d.fcmClient.SendDryRun(context.Background(), msg)
		}
		if err != nil {
			// Only "unregistered" means the app is gone: InvalidArgument
			// can be the message's fault, and would mark every device
			// checked that day as dead.
			return &Result{Token: notif.Token, BadToken: messaging.IsUnregistered(err), Err: err}
		}
		if !notif.CheckDelivers {
			return &Result{Token: notif.Token, ValidatedOnly: true}
		}
		return &Result{Token: notif.Token, Success: true}
	}

	data := make(map[string]string, len(notif.Data)+2)
	for k, v := range notif.Data {
		data[k] = v
	}
	data["title"] = notif.Title
	data["body"] = notif.Body

	data["channel"] = androidChannelID(notif.Category)
	// Data-only: the app always builds the notification itself, with the
	// sender's avatar. A notification block would be shown by the system
	// instead, as plain text, whenever the app isn't in the foreground.
	msg := &messaging.Message{
		Token: notif.Token,
		Data:  data,
		Android: &messaging.AndroidConfig{
			Priority: "high",
		},
	}

	_, err := d.fcmClient.Send(context.Background(), msg)
	if err != nil {
		badToken := messaging.IsUnregistered(err) || messaging.IsInvalidArgument(err)
		if badToken {
			log.Printf("fcm: bad token %s…: %v", TokenPrefix(notif.Token), err)
		}
		return &Result{Token: notif.Token, BadToken: badToken, Err: err}
	}

	return &Result{Token: notif.Token, Success: true}
}

// TokenPrefix returns a short, log-safe prefix of a device token. For a Web
// Push endpoint, whose prefix is always "https://", it returns the host and
// the last few characters instead, so log lines tell devices apart.
func TokenPrefix(token string) string {
	if strings.HasPrefix(token, "https://") {
		if u, err := url.Parse(token); err == nil && len(token) > 6 {
			return u.Host + "…" + token[len(token)-6:]
		}
	}
	if len(token) <= 8 {
		return token
	}
	return token[:8]
}

// APNs and FCM reject payloads over 4 KB. FCM reports that as an invalid
// argument, which reads as a bad token and would clear the user's device, so
// keep each field within a budget that fits even with FCM's duplicated title
// and body. Links and image URLs are dropped rather than cut, since a cut URL
// is broken.
const (
	maxNativeTitle = 150
	maxNativeBody  = 500
	maxNativeText  = 300 // subjectText
	maxNativeURL   = 400
	maxNativeOther = 128
	maxNativeLink  = 700 // DataDetails
	// maxNativeTotal: past this the details link is dropped (the expanded
	// view then shows what the push has), to stay clear of 4 KB.
	maxNativeTotal = 3700
)

func fitNativePayload(n *Notification) *Notification {
	out := *n
	out.Title = truncateUTF8(n.Title, maxNativeTitle)
	out.Body = truncateUTF8(n.Body, maxNativeBody)
	out.Data = make(map[string]string, len(n.Data))
	for k, v := range n.Data {
		switch k {
		case "subjectText":
			v = truncateUTF8(v, maxNativeText)
		case "uri", "deepLink", "fromAvatar", "appFavicon", DataImage, DataThread:
			if len(v) > maxNativeURL {
				v = ""
			}
		case DataDetails:
			if len(v) > maxNativeLink {
				v = ""
			}
		default:
			if len(v) > maxNativeOther {
				v = ""
			}
		}
		if v != "" {
			out.Data[k] = v
		}
	}
	// Measured as encoded (escaping can multiply text): drop the extras
	// in order, then cut the body, then the title, until it fits.
	for _, k := range []string{DataDetails, "subjectText", "fromAvatar", "appFavicon", DataImage, "deepLink", "fromName", "appName", "fromHandle"} {
		if nativeSize(&out) <= maxNativeTotal {
			return &out
		}
		delete(out.Data, k)
	}
	for nativeSize(&out) > maxNativeTotal && (out.Body != "" || out.Title != "") {
		if out.Body != "" {
			out.Body = shrinkUTF8(out.Body)
		} else {
			out.Title = shrinkUTF8(out.Title)
		}
	}
	return &out
}

// shrinkUTF8 cuts s to about two thirds, on a character boundary.
func shrinkUTF8(s string) string {
	keep := len(s) * 2 / 3
	if keep < 8 {
		return ""
	}
	return truncateUTF8(s, keep)
}

// nativeSize is the push's size as encoded, with FCM's title and body
// twice (notification and data); escaping counts.
func nativeSize(n *Notification) int {
	b, err := json.Marshal(map[string]any{
		"data":         n.Data,
		"title":        n.Title,
		"body":         n.Body,
		"notification": map[string]string{"title": n.Title, "body": n.Body},
	})
	if err != nil {
		return 1 << 20
	}
	return len(b)
}
