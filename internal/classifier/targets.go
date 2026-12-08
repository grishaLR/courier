package classifier

import (
	"encoding/json"
	"strings"

	"github.com/grishalr/courier-social/internal/jetstream"
)

// ReferencedDIDs returns every DID a record mentions, in at:// URIs, as a
// follow subject, in mention facets or anywhere else, in one pass over the
// raw JSON. A record can only notify the DIDs it mentions, so this is a
// superset of who Classify can match.
func ReferencedDIDs(record json.RawMessage) []string {
	var out []string
	seen := map[string]bool{}
	s := record
	for i := 0; i+4 < len(s); i++ {
		if s[i] != 'd' || s[i+1] != 'i' || s[i+2] != 'd' || s[i+3] != ':' {
			continue
		}
		// Only at the start of a value or URI authority, not inside a word.
		if i > 0 && s[i-1] != '"' && s[i-1] != '/' {
			continue
		}
		j := i + 4
		for j < len(s) && didChar(s[j]) {
			j++
		}
		if d := string(s[i:j]); j > i+4 && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
		i = j
	}
	return out
}

func didChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '.' || c == ':' || c == '_' || c == '%' || c == '-'
}

// ClassifyWatched classifies a commit for every watched user it refers to.
// Its cost is one scan of the record plus one Classify per referenced
// watched user, however many users are watched. As with Spacedust, the only
// writes skipped are a user's own (Classify skips those).
func ClassifyWatched(event *jetstream.Event, watched func(did string) bool) []*Notification {
	return ClassifyFor(event, func(did string) (string, string, bool) {
		return did, "", watched(did)
	})
}

// ClassifyFor is ClassifyWatched where a DID the record names can stand for
// someone else: route says who a DID is for (a watched user's own DID, or
// an alias of theirs such as a Tangled repo's DID) and, for an alias, the
// record to use as the subject (the repo). Writes by the person it's for
// are skipped (starring your own repo).
func ClassifyFor(event *jetstream.Event, route func(did string) (owner, subject string, ok bool)) []*Notification {
	if event.Commit == nil {
		return nil
	}
	candidates := ReferencedDIDs(event.Commit.Record)
	// A record keyed by the person ("$rkey" sources: org.tangled follows)
	// names them only in its key.
	if rk := event.Commit.RKey; strings.HasPrefix(rk, "did:") && hasRKeySource(event.Commit.Collection) {
		candidates = append(candidates, rk)
	}
	var out []*Notification
	seen := map[string]bool{}
	for _, did := range candidates {
		owner, subject, ok := route(did)
		if !ok || seen[owner] || event.Did == owner {
			continue
		}
		n := Classify(event, did)
		if n == nil {
			continue
		}
		seen[owner] = true
		if owner != did {
			n.ForDID = owner
			if n.SubjectURI == "" {
				n.SubjectURI = subject
			}
		}
		out = append(out, n)
	}
	return out
}
