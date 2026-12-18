package runtimeaudit

import (
	"context"
	"testing"
	"time"

	"dont/internal/rooms"
	"dont/internal/shards"
)

type protectedScope struct {
	ids      map[string]uint64
	observed int
}

func (p *protectedScope) ActiveRooms() map[string]uint64 { return p.ids }
func (p *protectedScope) Observe(_ context.Context, room rooms.Room, _ []rooms.World, samples map[string]shards.RuntimeStatus, revision uint64) {
	if revision == p.ids[room.ID] && samples["world"].SessionExists {
		p.observed++
	}
}

type scopeCatalog struct {
	auditRooms
	lists int
}

func (c *scopeCatalog) List() ([]rooms.Room, error) { c.lists++; return c.auditRooms.List() }
func TestProtectionReusesAuditAndAvoidsGlobalCatalog(t *testing.T) {
	s, runtime, room, world := newAuditService(t)
	catalog := &scopeCatalog{auditRooms: auditRooms{room: room, worlds: []rooms.World{world}}}
	s.rooms = catalog
	scope := &protectedScope{ids: map[string]uint64{room.ID: 42}}
	s.ConfigureProtection(scope)
	if s.pollDelay(time.Second) != 15*time.Second {
		t.Fatal("no protection watch")
	}
	previous := s.observe(context.Background(), nil, false)
	if scope.observed != 1 || runtime.calls != 1 || catalog.lists != 0 {
		t.Fatalf("extra scans: %+v %d %d", scope, runtime.calls, catalog.lists)
	}
	s.requestFastPolling()
	s.observe(context.Background(), previous, true)
	if scope.observed != 2 || runtime.calls != 2 || catalog.lists != 1 {
		t.Fatal("duplicated fast watch reads")
	}
	scope.ids = nil
	s.now = func() time.Time { return time.Now().Add(5 * time.Minute) }
	if s.pollDelay(time.Second) != 0 {
		t.Fatal("inactive guard still polling")
	}
}

type maintenanceScope struct{ protectedScope }

func (p *maintenanceScope) MaintenanceStopPending(room, world string) bool {
	return room == "room" && world == "world"
}

func TestMaintenanceAndWithdrawnStopsClassifyActualExit(t *testing.T) {
	for _, kind := range []string{"maintenance", "canceled job", "rejected command", "unrelated cancellation"} {
		t.Run(kind, func(t *testing.T) {
			s, _, room, world := newAuditService(t)
			want := EventUnexpectedExit
			if kind == "maintenance" {
				s.ConfigureProtection(&maintenanceScope{})
				want = EventStopped
			} else {
				req := ActionRequest{Action: "stop", RoomID: room.ID, WorldIDs: []string{world.ID}, JobID: "job", Source: SourceAPI}
				if kind == "rejected command" {
					req.JobID, req.RequestID = "", "request"
				}
				if err := s.RecordAction(req); err != nil {
					t.Fatal(err)
				}
				if kind == "unrelated cancellation" {
					req.JobID = "another"
					want = EventStopped
				}
				s.WithdrawExit(room.ID, world.ID, req.JobID, req.RequestID)
			}
			s.recordTransition(room, world, observedRuntime{state: shards.RuntimeRunning, sessionExists: true}, observedRuntime{state: shards.RuntimeStopped}, shards.RuntimeStatus{State: shards.RuntimeStopped})
			exit, err := s.LatestExit(room.ID, world.ID)
			if err != nil || exit == nil || exit.Type != want {
				t.Fatalf("expected %s got %+v err=%v", want, exit, err)
			}
		})
	}
}
