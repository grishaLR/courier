// Package appicons finds a clean, square icon for each app in the catalog,
// for the badge on notification avatars.
//
// Catalog "favicons" are often wide social-share banners, SVG or WebP
// (which notifications can't show), or missing. Instead, Courier reads the
// app's own site, the way a phone does when you add it to the home screen:
// apple-touch-icon, then the web manifest's icons, then <link rel=icon>.
// The best square image is normalized to a 128px PNG and cached.
package appicons

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"golang.org/x/net/html"
	"golang.org/x/sync/singleflight"
)

const (
	// Size is the edge of the icons served, in pixels.
	Size = 128

	cacheFor    = 7 * 24 * time.Hour
	missFor     = 24 * time.Hour
	maxPage     = 1 << 20
	maxImage    = 4 << 20
	maxEdge     = 4096
	minEdge     = 32
	maxAttempts = 6
)

// ErrNoIcon means no usable square icon was found.
var ErrNoIcon = errors.New("no icon")

type Resolver struct {
	rdb    *redis.Client
	client *http.Client
	group  singleflight.Group
}

// New takes an HTTP client that refuses private addresses (app URLs come
// from a public catalog).
func New(rdb *redis.Client, client *http.Client) *Resolver {
	return &Resolver{rdb: rdb, client: client}
}

func cacheKey(appURL string) string { return "appicon:" + appURL }

// Icon returns the PNG icon for the app at appURL. fallback is a catalog
// image URL tried last.
func (r *Resolver) Icon(ctx context.Context, appURL, fallback string) ([]byte, error) {
	if b, err := r.rdb.Get(ctx, cacheKey(appURL)).Bytes(); err == nil {
		if len(b) == 0 {
			return nil, ErrNoIcon
		}
		return b, nil
	}
	v, err, _ := r.group.Do(appURL, func() (any, error) {
		// Detached: one slow caller giving up shouldn't fail the others.
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		icon, err := r.find(fctx, appURL, fallback)
		switch {
		case err == nil:
			r.rdb.Set(fctx, cacheKey(appURL), icon, cacheFor)
		case errors.Is(err, ErrNoIcon):
			r.rdb.Set(fctx, cacheKey(appURL), []byte{}, missFor)
		}
		return icon, err
	})
	if err != nil {
		return nil, err
	}
	return v.([]byte), nil
}

type candidate struct {
	url  string
	size int // declared edge, 0 if unknown
	rank int // lower is better at equal size
}

func (r *Resolver) find(ctx context.Context, appURL, fallback string) ([]byte, error) {
	base, err := url.Parse(appURL)
	if err != nil || base.Scheme != "https" || base.Host == "" {
		return nil, ErrNoIcon
	}
	cands := r.discover(ctx, base)
	cands = append(cands,
		candidate{url: base.ResolveReference(&url.URL{Path: "/apple-touch-icon.png"}).String(), size: 180, rank: 3},
	)
	if fallback != "" {
		cands = append(cands, candidate{url: fallback, rank: 5})
	}
	// Biggest declared first (up to 512: larger is wasted bytes), then
	// by kind of source.
	sort.SliceStable(cands, func(i, j int) bool {
		si, sj := min(cands[i].size, 512), min(cands[j].size, 512)
		if si != sj {
			return si > sj
		}
		return cands[i].rank < cands[j].rank
	})
	seen := map[string]bool{}
	tried := 0
	for _, c := range cands {
		if seen[c.url] || tried >= maxAttempts {
			continue
		}
		seen[c.url] = true
		tried++
		if icon, err := r.fetchIcon(ctx, c.url); err == nil {
			return icon, nil
		}
	}
	return nil, ErrNoIcon
}

// discover reads the app's home page and web manifest for icon links.
func (r *Resolver) discover(ctx context.Context, base *url.URL) []candidate {
	body, err := r.get(ctx, base.String(), maxPage)
	if err != nil {
		return nil
	}
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	var out []candidate
	var manifest string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "link" {
			var rel, href, sizes, typ string
			for _, a := range n.Attr {
				switch strings.ToLower(a.Key) {
				case "rel":
					rel = strings.ToLower(a.Val)
				case "href":
					href = a.Val
				case "sizes":
					sizes = a.Val
				case "type":
					typ = a.Val
				}
			}
			if href != "" {
				ref, err := base.Parse(href)
				if err == nil && ref.Scheme == "https" {
					switch {
					case strings.Contains(rel, "apple-touch-icon"):
						out = append(out, candidate{url: ref.String(), size: orDefault(edge(sizes), 180), rank: 0})
					case strings.Contains(rel, "manifest"):
						manifest = ref.String()
					case hasWord(rel, "icon") && !strings.Contains(typ, "svg"):
						out = append(out, candidate{url: ref.String(), size: edge(sizes), rank: 2})
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	if manifest != "" {
		out = append(out, r.manifestIcons(ctx, manifest)...)
	}
	return out
}

func (r *Resolver) manifestIcons(ctx context.Context, manifestURL string) []candidate {
	body, err := r.get(ctx, manifestURL, maxPage)
	if err != nil {
		return nil
	}
	var m struct {
		Icons []struct {
			Src     string `json:"src"`
			Sizes   string `json:"sizes"`
			Type    string `json:"type"`
			Purpose string `json:"purpose"`
		} `json:"icons"`
	}
	if json.Unmarshal(body, &m) != nil {
		return nil
	}
	base, _ := url.Parse(manifestURL)
	var out []candidate
	for _, ic := range m.Icons {
		if strings.Contains(ic.Type, "svg") || strings.Contains(ic.Purpose, "monochrome") {
			continue
		}
		ref, err := base.Parse(ic.Src)
		if err != nil || ref.Scheme != "https" {
			continue
		}
		rank := 1
		if strings.Contains(ic.Purpose, "maskable") && !strings.Contains(ic.Purpose, "any") {
			rank = 4 // padded for masks: looks small in a badge
		}
		out = append(out, candidate{url: ref.String(), size: edge(ic.Sizes), rank: rank})
	}
	return out
}

// fetchIcon downloads an image and returns it as a Size×Size PNG, if it is
// square enough to be an icon.
func (r *Resolver) fetchIcon(ctx context.Context, src string) ([]byte, error) {
	if strings.HasPrefix(src, "data:") {
		return nil, ErrNoIcon
	}
	body, err := r.get(ctx, src, maxImage)
	if err != nil {
		return nil, err
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	w, h := cfg.Width, cfg.Height
	if w < minEdge || h < minEdge || w > maxEdge || h > maxEdge {
		return nil, fmt.Errorf("icon is %dx%d", w, h)
	}
	if ratio := float64(w) / float64(h); ratio < 0.9 || ratio > 1.1 {
		return nil, fmt.Errorf("icon is %dx%d, not square", w, h)
	}
	img, _, err := image.Decode(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	dst := image.NewNRGBA(image.Rect(0, 0, Size, Size))
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, img.Bounds(), draw.Over, nil)
	var out bytes.Buffer
	if err := png.Encode(&out, dst); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (r *Resolver) get(ctx context.Context, u string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Courier/1.0 (+https://courier.social)")
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", u, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%s: too large", u)
	}
	return body, nil
}

// edge reads the largest square edge from a sizes attribute ("180x180",
// "16x16 32x32", "any").
func edge(sizes string) int {
	best := 0
	for _, s := range strings.Fields(strings.ToLower(sizes)) {
		w, h, ok := strings.Cut(s, "x")
		if !ok || w != h {
			continue
		}
		if n, err := strconv.Atoi(w); err == nil && n > best {
			best = n
		}
	}
	return best
}

func orDefault(n, d int) int {
	if n == 0 {
		return d
	}
	return n
}

func hasWord(s, word string) bool {
	for _, f := range strings.Fields(s) {
		if f == word {
			return true
		}
	}
	return false
}
