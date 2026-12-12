package handlers

import (
	"context"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/reports"
	"github.com/redis/go-redis/v9"
)

func TestReportIsSavedAndPassedOn(t *testing.T) {
	store := reports.New(redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()}))
	var got []reports.Report
	h := NewReportHandlers(store, func(r reports.Report) { got = append(got, r) })

	w := call(h.Submit, "POST", "/report", `{"category":"child_safety","subject":"https://bsky.app/profile/x/post/1","text":"please look"}`, me, "s", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "received") {
		t.Fatalf("submit: %d %s", w.Code, w.Body)
	}
	if len(got) != 1 || got[0].DID != me || got[0].Category != "child_safety" {
		t.Fatalf("passed on: %+v", got)
	}
	if kept, _ := store.Recent(context.Background(), 5); len(kept) != 1 {
		t.Fatalf("kept: %+v", kept)
	}

	if w := call(h.Submit, "POST", "/report", `{"category":"bogus","text":"x"}`, me, "s", ""); w.Code != 400 {
		t.Fatalf("bad category: %d", w.Code)
	}
	if w := call(h.Submit, "POST", "/report", `{"category":"spam","text":"x"}`, "", "", ""); w.Code != 401 {
		t.Fatalf("signed out: %d", w.Code)
	}
}
