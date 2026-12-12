// Package reports keeps the concerns people send from the app's "Report a
// concern" screen (Google Play's child safety standards ask for a way to
// report from inside the app). Each report is kept for 90 days so it can be
// acted on, and the admins get a push as it arrives.
package reports

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
)

// Categories a report can have. childSafety is the one Google asks about.
var Categories = map[string]string{
	"child_safety": "Child safety",
	"abuse":        "Abuse or harassment",
	"spam":         "Spam",
	"bug":          "Something isn't working",
	"other":        "Something else",
}

const (
	// Keep is how long a report is kept.
	Keep = 90 * 24 * time.Hour
	// MaxText and MaxSubject bound what a report may hold, in characters.
	MaxText    = 2000
	MaxSubject = 500
	// PerHour is how many reports one account may send in an hour.
	PerHour = 10

	indexKey = "reports"
)

var (
	ErrCategory = errors.New("unknown category")
	ErrEmpty    = errors.New("say what the concern is, or link to it")
	ErrTooLong  = errors.New("report too long")
	ErrLimit    = errors.New("too many reports; try again later")
)

// Report is one concern, as sent and as stored.
type Report struct {
	ID       string    `json:"id"`
	DID      string    `json:"did"`
	Category string    `json:"category"`
	Subject  string    `json:"subject,omitempty"` // a link to the post or account
	Text     string    `json:"text,omitempty"`
	At       time.Time `json:"at"`
}

type Store struct{ rdb *redis.Client }

func New(rdb *redis.Client) *Store { return &Store{rdb: rdb} }

func reportKey(id string) string { return "report:" + id }
func rateKey(did string) string  { return "report_rate:" + did }

// Validate trims a report's fields and checks them.
func Validate(r *Report) error {
	r.Category = strings.TrimSpace(r.Category)
	r.Subject = strings.TrimSpace(r.Subject)
	r.Text = strings.TrimSpace(r.Text)
	if _, ok := Categories[r.Category]; !ok {
		return ErrCategory
	}
	if r.Subject == "" && r.Text == "" {
		return ErrEmpty
	}
	if utf8.RuneCountInString(r.Text) > MaxText || utf8.RuneCountInString(r.Subject) > MaxSubject {
		return ErrTooLong
	}
	return nil
}

// Save checks and stores a report from r.DID, giving it an ID and a time.
func (s *Store) Save(ctx context.Context, r *Report) error {
	if err := Validate(r); err != nil {
		return err
	}
	// The count and its expiry in one round trip: an expiry lost between two
	// calls would leave the account over the limit for good. ExpireNX sets
	// it only when the key has none, so the hour starts at the first report.
	pipe := s.rdb.TxPipeline()
	incr := pipe.Incr(ctx, rateKey(r.DID))
	pipe.ExpireNX(ctx, rateKey(r.DID), time.Hour)
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	if incr.Val() > PerHour {
		return ErrLimit
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	r.ID = hex.EncodeToString(b[:])
	r.At = time.Now().UTC()
	pipe = s.rdb.TxPipeline()
	pipe.HSet(ctx, reportKey(r.ID), map[string]any{
		"id": r.ID, "did": r.DID, "category": r.Category,
		"subject": r.Subject, "text": r.Text, "at": r.At.Format(time.RFC3339),
	})
	pipe.Expire(ctx, reportKey(r.ID), Keep)
	pipe.ZAdd(ctx, indexKey, redis.Z{Score: float64(r.At.Unix()), Member: r.ID})
	// The index forgets reports past their time.
	pipe.ZRemRangeByScore(ctx, indexKey, "-inf", formatScore(r.At.Add(-Keep)))
	_, err := pipe.Exec(ctx)
	return err
}

// Recent returns the reports still kept, newest first.
func (s *Store) Recent(ctx context.Context, limit int64) ([]Report, error) {
	ids, err := s.rdb.ZRevRange(ctx, indexKey, 0, limit-1).Result()
	if err != nil {
		return nil, err
	}
	var out []Report
	for _, id := range ids {
		m, err := s.rdb.HGetAll(ctx, reportKey(id)).Result()
		if err != nil {
			return nil, err
		}
		if len(m) == 0 {
			continue
		}
		at, _ := time.Parse(time.RFC3339, m["at"])
		out = append(out, Report{ID: m["id"], DID: m["did"], Category: m["category"],
			Subject: m["subject"], Text: m["text"], At: at})
	}
	return out, nil
}

func formatScore(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }
