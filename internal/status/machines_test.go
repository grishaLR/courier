package status

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/wsloop"
	"github.com/redis/go-redis/v9"
)

// Spacedust down on one machine only: nothing is delayed, the other delivers.
func TestOneMachineDownIsNotAnOutage(t *testing.T) {
	sd, js, _ := Merge([]MachineHealth{
		{Machine: "a", Spacedust: downFor(10 * time.Minute), Jetstream: up()},
		{Machine: "b", Spacedust: up(), Jetstream: up()},
	})
	if r := Build(Inputs{Now: now, Spacedust: sd, Jetstream: js}); r.State != OK || r.Banner != "" {
		t.Fatalf("got %s %q", r.State, r.Banner)
	}
}

func TestDownEverywhereSinceTheLastMachineLostIt(t *testing.T) {
	sd, _, _ := Merge([]MachineHealth{
		{Machine: "a", Spacedust: downFor(10 * time.Minute)},
		{Machine: "b", Spacedust: downFor(3 * time.Minute)},
	})
	if sd.Connected || !sd.DownSince.Equal(now.Add(-3*time.Minute)) {
		t.Fatalf("got %+v", sd)
	}
}

// A standby whose Jetstream can't connect isn't covering anything.
func TestStandbyCoversOnlyWhenConnected(t *testing.T) {
	if _, _, covering := Merge([]MachineHealth{{Machine: "a", Spacedust: downFor(time.Hour), Jetstream: downFor(time.Hour), Covering: true}}); covering {
		t.Fatal("covering with Jetstream down")
	}
	if _, _, covering := Merge([]MachineHealth{
		{Machine: "a", Spacedust: downFor(time.Hour), Jetstream: downFor(time.Hour), Covering: true},
		{Machine: "b", Spacedust: downFor(time.Hour), Jetstream: up(), Covering: true},
	}); !covering {
		t.Fatal("machine b covers")
	}
}

func TestBoardDropsExpiredMachines(t *testing.T) {
	mr := miniredis.RunT(t)
	b := NewBoard(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	ctx := context.Background()
	b.Publish(ctx, MachineHealth{Machine: "a", Spacedust: up(), At: now})
	b.TTL = time.Hour
	b.Publish(ctx, MachineHealth{Machine: "b", Spacedust: &wsloop.Health{DownSince: now}, At: now})
	mr.FastForward(2 * time.Minute)
	all, err := b.All(ctx)
	if err != nil || len(all) != 1 || all[0].Machine != "b" {
		t.Fatalf("got %+v, %v", all, err)
	}
	if members, _ := mr.Members(machinesKey); len(members) != 1 {
		t.Fatalf("set still lists %v", members)
	}
}
