package handlers

import (
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/grishalr/courier-social/internal/appicons"
	"github.com/grishalr/courier-social/internal/registry"
)

// IconHandler serves each catalog app's icon, normalized to a square PNG,
// at /icons/{host}.png (see internal/appicons).
type IconHandler struct {
	icons *appicons.Resolver
}

func NewIconHandler(icons *appicons.Resolver) *IconHandler { return &IconHandler{icons: icons} }

// IconURL is where an app's icon is served, or "" if the app has no URL.
func IconURL(apiBase string, app *registry.CatalogApp) string {
	host := registry.AppHost(app)
	if host == "" || !strings.HasPrefix(app.AppURL, "https://") {
		return ""
	}
	return strings.TrimRight(apiBase, "/") + "/icons/" + host + ".png"
}

// GET /icons/{file} — file is "<host>.png".
func (h *IconHandler) Serve(w http.ResponseWriter, r *http.Request) {
	host, ok := strings.CutSuffix(chi.URLParam(r, "file"), ".png")
	app, found := registry.CatalogByHost(host)
	if !ok || !found {
		http.NotFound(w, r)
		return
	}
	icon, err := h.icons.Icon(r.Context(), app.AppURL, app.FaviconURL)
	if errors.Is(err, appicons.ErrNoIcon) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("icons: %s: %v", host, err)
		http.Error(w, "icon unavailable", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(icon)
}
