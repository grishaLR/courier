package watchsync

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// machine is one server's watched set.
type machine struct {
	mu   sync.Mutex
	set  map[string]bool
	adds int
}

func (m *machine) syncer(rdb *redis.Client) *Syncer {
	return &Syncer{
		RDB: rdb,
		Watching: func(d string) bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.set[d]
		},
		Local: func() []string {
			m.mu.Lock()
			defer m.mu.Unlock()
			var out []string
			for d := range m.set {
				out = append(out, d)
			}
			return out
		},
		Add: func(d string) {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.set[d] = true
			m.adds++
		},
		Remove: func(d string) {
			m.mu.Lock()
			defer m.mu.Unlock()
			delete(m.set, d)
		},
		Interval: time.Hour, // tests call Reconcile directly
	}
}

func (m *machine) sorted() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for d := range m.set {
		out = append(out, d)
	}
	slices.Sort(out)
	return out
}

func setup(t *testing.T) *redis.Client {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })
	return rdb
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// A registration on machine A reaches machine B at once.
func TestAnnouncedChangesReachOtherMachines(t *testing.T) {
	rdb := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := &machine{set: map[string]bool{}}
	go b.syncer(rdb).Run(ctx)
	time.Sleep(50 * time.Millisecond) // let the subscription start

	rdb.SAdd(ctx, Key, "did:plc:a")
	Publish(ctx, rdb, "add", "did:plc:a")
	waitFor(t, "B watching the new user", func() bool { return slices.Equal(b.sorted(), []string{"did:plc:a"}) })

	rdb.SRem(ctx, Key, "did:plc:a")
	Publish(ctx, rdb, "remove", "did:plc:a")
	waitFor(t, "B dropping the user", func() bool { return len(b.sorted()) == 0 })
}

// A machine that missed announcements catches up from Redis.
func TestReconcileCatchesUp(t *testing.T) {
	rdb := setup(t)
	ctx := context.Background()
	rdb.SAdd(ctx, Key, "did:plc:a", "did:plc:b")
	m := &machine{set: map[string]bool{"did:plc:b": true, "did:plc:gone": true}}
	m.syncer(rdb).Reconcile(ctx)
	if got := m.sorted(); !slices.Equal(got, []string{"did:plc:a", "did:plc:b"}) {
		t.Fatalf("got %v", got)
	}
	if m.adds != 1 {
		t.Fatalf("added %d, want only the missing one", m.adds)
	}
}

// A user registered here after the snapshot was read must not be removed.
func TestReconcileKeepsUsersRegisteredDuringIt(t *testing.T) {
	rdb := setup(t)
	ctx := context.Background()
	m := &machine{set: map[string]bool{}}
	s := m.syncer(rdb)
	local := s.Local
	s.Local = func() []string {
		// Registered between SMembers and this call.
		rdb.SAdd(ctx, Key, "did:plc:new")
		m.mu.Lock()
		m.set["did:plc:new"] = true
		m.mu.Unlock()
		return local()
	}
	s.Reconcile(ctx)
	if got := m.sorted(); !slices.Equal(got, []string{"did:plc:new"}) {
		t.Fatalf("got %v, want the new user kept", got)
	}
}

// Announcements a machine already agrees with (its own echoes) change nothing.
func TestOwnEchoIsANoOp(t *testing.T) {
	m := &machine{set: map[string]bool{"did:plc:a": true}}
	s := m.syncer(nil)
	s.apply("add did:plc:a")
	s.apply("remove did:plc:b")
	s.apply("bogus")
	if m.adds != 0 || !slices.Equal(m.sorted(), []string{"did:plc:a"}) {
		t.Fatalf("adds=%d set=%v", m.adds, m.sorted())
	}
}
