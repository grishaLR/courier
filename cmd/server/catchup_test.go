package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/api/handlers"
	"github.com/grishalr/courier-social/internal/catchup"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/redis/go-redis/v9"
)

type catchupReply struct {
	Windows  []catchupWindow `json:"windows"`
	Checking bool            `json:"checking"`
}

// "Check for missed activity" mustn't wait for the run: the apps would time
// out (Android gives up after 10s) and, with the run tied to the request,
// cut it short so it recorded nothing.
func TestCatchupCheckRunsInTheBackground(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	now := time.Now()
	win := catchup.Window{From: now.Add(-time.Hour), To: now.Add(-50 * time.Minute)}
	rdb.ZAdd(context.Background(), "catchup:windows", redis.Z{Score: float64(win.From.UnixMilli()), Member: win.ID()})

	release := make(chan struct{})
	var runs atomic.Int32
	bf := catchup.NewBackfiller(rdb, nil, "")
	bf.Targets = func(ctx context.Context, did string, w catchup.Window) []string {
		runs.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil // nothing to ask about: done, found 0
	}
	bf.Deliver = func(context.Context, string, catchup.Link) bool { return false }
	c := &catchupRunner{rdb: rdb, reg: registry.New(rdb), now: time.Now, bf: bf}
	call := func(method string) (catchupReply, time.Duration) {
		ctx, cancel := context.WithCancel(handlers.WithAuthedDID(context.Background(), "did:plc:me"))
		req := httptest.NewRequest(method, "/catchup", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		start := time.Now()
		c.handler(rec, req)
		took := time.Since(start)
		cancel() // the app hangs up
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", method, rec.Code)
		}
		var r catchupReply
		if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		return r, took
	}

	r, took := call(http.MethodPost)
	if took > time.Second || !r.Checking || len(r.Windows) != 1 || r.Windows[0].Done {
		t.Fatalf("first tap: took %s, %+v", took, r)
	}
	if r, _ = call(http.MethodPost); !r.Checking { // a second tap joins the first
		t.Fatalf("second tap: %+v", r)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		r, _ = call(http.MethodGet)
		if !r.Checking {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("still checking")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !r.Windows[0].Done || r.Windows[0].Found != 0 {
		t.Fatalf("after: %+v", r)
	}
	if n := runs.Load(); n != 1 {
		t.Fatalf("ran %d times, want 1", n)
	}
	if r, _ = call(http.MethodPost); r.Checking { // done: nothing to start
		t.Fatalf("tap after done: %+v", r)
	}
}
