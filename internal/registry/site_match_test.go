package registry

import "testing"

func TestMatchAppBySite(t *testing.T) {
	saved := loadedCatalog
	defer func() { loadedCatalog = saved }()
	loadedCatalog = []CatalogApp{
		{CollectionPrefix: "pub.leaflet", AppName: "Leaflet", AppURL: "https://leaflet.pub"},
		{CollectionPrefix: "blog.pckt", AppName: "pckt", AppURL: "https://www.pckt.blog/"},
		{CollectionPrefix: "x.client", AppName: "Other client", AppURL: "https://leaflet.pub", AlternativeFor: "pub.leaflet"},
	}
	for site, want := range map[string]string{
		"https://grishaspoems.leaflet.pub":   "Leaflet",
		"https://leaflet.pub/p/x":            "Leaflet",
		"https://grisha.pckt.blog":           "pckt",
		"https://WWW.PCKT.BLOG/about":        "pckt",
		"https://notleaflet.pub":             "", // not under leaflet.pub
		"https://grishalr.protoimsg.dev":     "",
		"at://did:plc:x/site.standard.pub/1": "",
		"":                                   "",
	} {
		got := ""
		if app := MatchAppBySite(site); app != nil {
			got = app.AppName
		}
		if got != want {
			t.Errorf("MatchAppBySite(%q) = %q, want %q", site, got, want)
		}
	}
}
