package classifier

import (
	"encoding/json"
	"strings"
	"sync"
)

// RKeyPath is a source path meaning "the record key is the person": some
// apps key a follow by the DID followed (org.tangled.graph.follow). Only the
// firehose sees record keys, so Spacedust and Constellation can't match it.
const RKeyPath = "$rkey"

var (
	sourcesMu sync.RWMutex
	sources   map[string][]string // collection → paths
)

// SetSources sets the "collection:path" sources (the catalog's) that say
// which fields of other apps' records point at the person they're for.
func SetSources(list []string) {
	m := make(map[string][]string)
	for _, s := range list {
		collection, path, ok := strings.Cut(s, ":")
		if !ok || collection == "" || path == "" {
			continue
		}
		m[collection] = append(m[collection], path)
	}
	sourcesMu.Lock()
	sources = m
	sourcesMu.Unlock()
}

var (
	kindsMu sync.RWMutex
	kinds   map[string]NotificationType // "collection:path" → type
)

// SetKinds sets the catalog's kinds: the notification a source makes when
// its collection's name doesn't say (a pckt note is a reply at
// reply.parent.uri, a comment at subject).
func SetKinds(m map[string]string) {
	k := make(map[string]NotificationType, len(m))
	for src, kind := range m {
		k[src] = NotificationType(kind)
	}
	kindsMu.Lock()
	kinds = k
	kindsMu.Unlock()
}

// KindFor is the type a record found at source makes: the catalog's kind
// for it, or one inferred from the collection's name.
func KindFor(source string) NotificationType {
	kindsMu.RLock()
	t, ok := kinds[source]
	kindsMu.RUnlock()
	if ok {
		return t
	}
	collection, _, _ := strings.Cut(source, ":")
	return inferTypeFromCollection(collection)
}

func hasRKeySource(collection string) bool {
	for _, p := range sourcePaths(collection) {
		if p == RKeyPath {
			return true
		}
	}
	return false
}

func sourcePaths(collection string) []string {
	sourcesMu.RLock()
	defer sourcesMu.RUnlock()
	return sources[collection]
}

// matchPaths returns base as a notification for did when one of the paths
// names them: their DID, or one of their records (then that's the subject).
func matchPaths(rkey string, record json.RawMessage, paths []string, did string, base *Notification) *Notification {
	var doc interface{}
	if err := json.Unmarshal(record, &doc); err != nil {
		return nil
	}
	for _, path := range paths {
		var values []string
		if path == RKeyPath {
			values = []string{rkey}
		} else {
			values = valuesAt(doc, strings.Split(path, "."))
		}
		for _, v := range values {
			source := base.Collection + ":" + path
			switch {
			case v == did, v == "at://"+did: // them
				base.Type = KindFor(source)
				base.Source = source
				return base
			case uriAuthorityIs(v, did): // one of their records
				base.Type = KindFor(source)
				base.Source = source
				base.SubjectURI = v
				return base
			}
		}
	}
	return nil
}

// valuesAt reads the strings at a dotted path, stepping into every element
// of an array on the way (as Spacedust's paths do: "facets.features.did").
func valuesAt(v interface{}, parts []string) []string {
	switch x := v.(type) {
	case []interface{}:
		var out []string
		for _, e := range x {
			out = append(out, valuesAt(e, parts)...)
		}
		return out
	case map[string]interface{}:
		if len(parts) == 0 {
			return nil
		}
		return valuesAt(x[parts[0]], parts[1:])
	case string:
		if len(parts) == 0 {
			return []string{x}
		}
	}
	return nil
}

// ValuesAt reads the strings at a dotted path in a record, as source paths
// do (stepping into arrays).
func ValuesAt(record json.RawMessage, path string) []string {
	var doc interface{}
	if err := json.Unmarshal(record, &doc); err != nil {
		return nil
	}
	return valuesAt(doc, strings.Split(path, "."))
}
