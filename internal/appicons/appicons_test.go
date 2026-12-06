package appicons

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/redis/go-redis/v9"
)

func pngOf(w, h int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		for y := 0; y < h; y++ {
			img.Set(x, y, color.NRGBA{200, 30, 90, 255})
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}

// Needs a disposable Redis: REDIS_TEST_ADDR=localhost:6399 go test ./internal/appicons
func testResolver(t *testing.T, h http.Handler) (*Resolver, string) {
	addr := os.Getenv("REDIS_TEST_ADDR")
	if addr == "" {
		t.Skip("REDIS_TEST_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { rdb.FlushDB(context.Background()); rdb.Close() })
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	return New(rdb, srv.Client()), srv.URL
}

func TestPrefersManifestIconOverBannerAndCaches(t *testing.T) {
	var hits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte(`<html><head>
			<link rel="icon" href="/favicon-16.png" sizes="16x16">
			<link rel="icon" type="image/svg+xml" href="/logo.svg">
			<link rel="manifest" href="/site.webmanifest">
		</head></html>`))
	})
	mux.HandleFunc("/site.webmanifest", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"icons":[{"src":"/icon-512.png","sizes":"512x512","type":"image/png"},{"src":"/mask.png","sizes":"1024x1024","purpose":"maskable"}]}`))
	})
	mux.HandleFunc("/icon-512.png", func(w http.ResponseWriter, r *http.Request) { w.Write(pngOf(512, 512)) })
	mux.HandleFunc("/mask.png", func(w http.ResponseWriter, r *http.Request) { w.Write(pngOf(10, 10)) }) // would fail
	mux.HandleFunc("/favicon-16.png", func(w http.ResponseWriter, r *http.Request) { w.Write(pngOf(16, 16)) })
	mux.HandleFunc("/og.png", func(w http.ResponseWriter, r *http.Request) { w.Write(pngOf(1200, 630)) })
	res, base := testResolver(t, mux)

	icon, err := res.Icon(context.Background(), base, base+"/og.png")
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(icon))
	if err != nil || img.Bounds().Dx() != Size || img.Bounds().Dy() != Size {
		t.Fatalf("icon %v, err %v", img.Bounds(), err)
	}
	before := hits.Load()
	if _, err := res.Icon(context.Background(), base, ""); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != before {
		t.Fatal("second call refetched instead of using the cache")
	}
}

func TestBannerOnlyIsNoIcon(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`<html></html>`)) })
	mux.HandleFunc("/og.png", func(w http.ResponseWriter, r *http.Request) { w.Write(pngOf(1200, 630)) })
	res, base := testResolver(t, mux)
	if _, err := res.Icon(context.Background(), base, base+"/og.png"); err != ErrNoIcon {
		t.Fatalf("err = %v, want ErrNoIcon", err)
	}
}

func TestEdge(t *testing.T) {
	for in, want := range map[string]int{"180x180": 180, "16x16 32x32": 32, "any": 0, "192x100": 0, "": 0} {
		if got := edge(in); got != want {
			t.Errorf("edge(%q) = %d, want %d", in, got, want)
		}
	}
}
