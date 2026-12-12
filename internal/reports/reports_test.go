package reports

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newStore(t *testing.T) (*Store, *miniredis.Miniredis) {
	mr := miniredis.RunT(t)
	return New(redis.NewClient(&redis.Options{Addr: mr.Addr()})), mr
}

func TestSaveKeepsAReportFor90Days(t *testing.T) {
	s, mr := newStore(t)
	ctx := context.Background()
	r := &Report{DID: "did:plc:me", Category: "child_safety", Subject: " at://x/post/1 ", Text: "  see this  "}
	if err := s.Save(ctx, r); err != nil {
		t.Fatal(err)
	}
	if r.ID == "" || r.At.IsZero() || r.Subject != "at://x/post/1" || r.Text != "see this" {
		t.Fatalf("saved: %+v", r)
	}
	if ttl := mr.TTL(reportKey(r.ID)); ttl != Keep {
		t.Fatalf("kept for %v", ttl)
	}
	got, err := s.Recent(ctx, 10)
	if err != nil || len(got) != 1 || got[0].Text != "see this" || got[0].DID != "did:plc:me" {
		t.Fatalf("recent: %+v %v", got, err)
	}
}

func TestSaveRejectsBadReports(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	for _, c := range []struct {
		r    Report
		want error
	}{
		{Report{Category: "nope", Text: "x"}, ErrCategory},
		{Report{Category: "spam", Text: "  "}, ErrEmpty},
		{Report{Category: "spam", Text: strings.Repeat("a", MaxText+1)}, ErrTooLong},
	} {
		r := c.r
		r.DID = "did:plc:me"
		if err := s.Save(ctx, &r); err != c.want {
			t.Errorf("%+v: got %v, want %v", c.r, err, c.want)
		}
	}
}

func TestSaveLimitsReportsPerHour(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	for i := 0; i < PerHour; i++ {
		if err := s.Save(ctx, &Report{DID: "did:plc:me", Category: "bug", Text: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Save(ctx, &Report{DID: "did:plc:me", Category: "bug", Text: "x"}); err != ErrLimit {
		t.Fatalf("got %v", err)
	}
	if err := s.Save(ctx, &Report{DID: "did:plc:other", Category: "bug", Text: "x"}); err != nil {
		t.Fatalf("another account: %v", err)
	}
}

// The hourly count always expires, an hour after the first report.
func TestRateCountExpires(t *testing.T) {
	s, mr := newStore(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := s.Save(ctx, &Report{DID: "did:plc:me", Category: "bug", Text: "x"}); err != nil {
			t.Fatal(err)
		}
		if ttl := mr.TTL(rateKey("did:plc:me")); ttl != time.Hour {
			t.Fatalf("report %d: count expires in %v", i, ttl)
		}
	}
	mr.FastForward(time.Hour)
	if mr.Exists(rateKey("did:plc:me")) {
		t.Fatal("count kept past the hour")
	}
}
