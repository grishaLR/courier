package threads

import (
	"context"
	"strings"

	"github.com/redis/go-redis/v9"
)

const (
	// maxHops bounds the walk up a thread from a reply.
	maxHops = 30
	// parentTTL keeps a post's parent as long as a thread can stay
	// followed without a reply.
	parentTTL = Quiet
	noParent  = "-" // cached: the post starts its thread
)

// Post is what matching needs of a reply.
type Post struct {
	URI      string
	Author   string
	Root     string
	Parent   string
	Mentions []string // DIDs mentioned in its text
}

// ReadPost reads a Bluesky post record.
func ReadPost(uri string, rec map[string]interface{}) Post {
	p := Post{URI: uri, Author: did(uri)}
	if reply, ok := rec["reply"].(map[string]interface{}); ok {
		p.Root = refURI(reply["root"])
		p.Parent = refURI(reply["parent"])
	}
	facets, _ := rec["facets"].([]interface{})
	for _, f := range facets {
		fm, _ := f.(map[string]interface{})
		features, _ := fm["features"].([]interface{})
		for _, ft := range features {
			m, _ := ft.(map[string]interface{})
			if t, _ := m["$type"].(string); t == "app.bsky.richtext.facet#mention" {
				if d, _ := m["did"].(string); d != "" {
					p.Mentions = append(p.Mentions, d)
				}
			}
		}
	}
	return p
}

// RootOf is the thread a post belongs to: its reply root, or itself.
func RootOf(uri string, rec map[string]interface{}) string {
	if p := ReadPost(uri, rec); p.Root != "" {
		return p.Root
	}
	return uri
}

func refURI(v interface{}) string {
	m, _ := v.(map[string]interface{})
	s, _ := m["uri"].(string)
	return s
}

// did is the repo of an at-uri.
func did(uri string) string {
	rest := strings.TrimPrefix(uri, "at://")
	if i := strings.IndexByte(rest, '/'); i > 0 {
		return rest[:i]
	}
	return rest
}

// Fetch gets a record by at-uri: nil, nil when it's gone.
type Fetch func(ctx context.Context, uri string) (map[string]interface{}, error)

// Matcher finds who a reply in a followed thread should notify.
type Matcher struct {
	Store *Store
	RDB   *redis.Client
	Fetch Fetch
}

// Match returns the followers of p's thread whose branch p is in. Left
// out: p's author; whoever p answers directly or mentions, since a reply
// or mention notification already tells them.
func (m *Matcher) Match(ctx context.Context, p Post) ([]string, error) {
	if p.Root == "" || p.Parent == "" {
		return nil, nil
	}
	m.remember(ctx, p.URI, p.Parent)
	followers, err := m.Store.Followers(ctx, p.Root)
	if err != nil || len(followers) == 0 {
		return nil, err
	}
	above := m.ancestors(ctx, p)
	skip := map[string]bool{p.Author: true, did(p.Parent): true}
	for _, d := range p.Mentions {
		skip[d] = true
	}
	var out []string
	for _, f := range followers {
		if skip[f] {
			continue
		}
		follow, err := m.Store.Get(ctx, f, p.Root)
		if err != nil || follow == nil {
			continue
		}
		for _, a := range follow.Anchors {
			if above[a] {
				out = append(out, f)
				break
			}
		}
	}
	return out, nil
}

// ancestors are the posts above p, from its parent up to the root, as
// far as they can be read within maxHops.
func (m *Matcher) ancestors(ctx context.Context, p Post) map[string]bool {
	above := map[string]bool{}
	cur := p.Parent
	for i := 0; i < maxHops && cur != "" && !above[cur]; i++ {
		above[cur] = true
		if cur == p.Root {
			break
		}
		next, err := m.parentOf(ctx, cur)
		if err != nil {
			break // can't see further up: anchors above stay unmatched
		}
		cur = next
	}
	return above
}

// parentOf is the post uri answers ("" at the top of a thread), cached.
func (m *Matcher) parentOf(ctx context.Context, uri string) (string, error) {
	if v, err := m.RDB.Get(ctx, parentKey(uri)).Result(); err == nil {
		if v == noParent {
			return "", nil
		}
		return v, nil
	}
	rec, err := m.Fetch(ctx, uri)
	if err != nil {
		return "", err
	}
	parent := ""
	if rec != nil {
		parent = ReadPost(uri, rec).Parent
	}
	m.remember(ctx, uri, parent)
	return parent, nil
}

func (m *Matcher) remember(ctx context.Context, uri, parent string) {
	if parent == "" {
		parent = noParent
	}
	m.RDB.Set(ctx, parentKey(uri), parent, parentTTL)
}

func parentKey(uri string) string { return "thread_parent:" + uri }
