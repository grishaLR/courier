package handlers

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/grishalr/courier-social/internal/registry"
)

func TestConnectScope(t *testing.T) {
	got := ConnectScope(&registry.PushConnector{
		PermissionSet: "social.colibri.beta.permissionPush",
		Service:       "did:web:api.colibri.social#colibri_notifs",
	})
	if want := "include:social.colibri.beta.permissionPush?aud=did:web:api.colibri.social%23colibri_notifs"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// Authorization servers only grant scopes the client_id document declares.
// That document is served by the website (web/public), not this server, so
// check it covers every connector in the catalog and the API callback.
func TestStaticClientMetadataCoversCatalog(t *testing.T) {
	apps, err := registry.LoadCatalogFromFile("../../web/public/app_catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	registry.SetCatalog(apps)
	t.Cleanup(func() { registry.SetCatalog(nil) })

	raw, err := os.ReadFile("../../web/public/oauth-client-metadata.json")
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Scope        string   `json:"scope"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	declared := strings.Fields(meta.Scope)
	for _, s := range strings.Fields(ClientScopes()) {
		if !slices.Contains(declared, s) {
			t.Errorf("web/public/oauth-client-metadata.json scope is missing %q", s)
		}
	}
	if !slices.Contains(meta.RedirectURIs, "https://api.courier.social/auth/callback") {
		t.Error("web/public/oauth-client-metadata.json must list https://api.courier.social/auth/callback")
	}
}
