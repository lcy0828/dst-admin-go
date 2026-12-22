package roomshare

import (
	"context"
	"strings"
	"time"

	"dont/internal/dstruntime"
	"dont/internal/rooms"
)

type ProfileReader interface {
	RoomInvitation(context.Context, string, string) (string, int, bool, error)
}

type Reader interface {
	ReadCurrentWorldState(context.Context, string, string) (dstruntime.CurrentWorldState, error)
	ReadPlayers(context.Context, string, string) (dstruntime.Snapshot, error)
}

type Summary struct {
	Name              string    `json:"name"`
	MaxPlayers        int       `json:"maxPlayers,omitempty"`
	PasswordProtected *bool     `json:"passwordProtected,omitempty"`
	Status            string    `json:"status"`
	Online            *int      `json:"online,omitempty"`
	Day               *int      `json:"day,omitempty"`
	Season            string    `json:"season,omitempty"`
	ObservedAt        time.Time `json:"observedAt"`
}

type cached struct {
	Summary
	revision string
}

func (s *Service) summary(ctx context.Context, r record) (Summary, error) {
	request := s.pending.DoChan(r.Revision, func() (any, error) {
		s.mu.Lock()
		value, ok := s.cache[r.RoomID]
		s.mu.Unlock()
		if ok && value.revision == r.Revision && s.now().Before(value.ObservedAt.Add(15*time.Second)) {
			return value.Summary, nil
		}
		select {
		case s.permits <- struct{}{}:
			defer func() { <-s.permits }()
		default:
			return nil, ErrBusy
		}
		read, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
		defer cancel()
		summary := s.collect(read, r.RoomID)
		s.mu.Lock()
		if len(s.cache) >= 128 {
			clear(s.cache)
		}
		s.cache[r.RoomID] = cached{Summary: summary, revision: r.Revision}
		s.mu.Unlock()
		return summary, nil
	})
	select {
	case <-ctx.Done():
		return Summary{}, ctx.Err()
	case result := <-request:
		if result.Err != nil {
			return Summary{}, result.Err
		}
		return result.Val.(Summary), nil
	}
}

func (s *Service) collect(ctx context.Context, id string) Summary {
	result := Summary{Status: "unknown", ObservedAt: s.now().UTC()}
	worlds, err := s.catalog.Worlds(id)
	if err != nil || len(worlds) == 0 || len(worlds) > 16 || s.reader == nil {
		return result
	}
	// Older inventory reports substitute directory names and a six-player
	// default. Only publish values confirmed by the game configuration.
	masterID := ""
	for _, world := range worlds {
		if world.IsMaster || world.Role == rooms.WorldRoleMaster {
			if masterID != "" {
				masterID = ""
				break
			}
			masterID = world.ID
		}
	}
	if s.profile != nil && masterID != "" {
		read, cancel := context.WithTimeout(ctx, time.Second)
		name, capacity, protected, err := s.profile.RoomInvitation(read, id, masterID)
		cancel()
		if err == nil {
			if validText(name, 256) && !strings.ContainsAny(name, "\r\n") {
				result.Name = name
			}
			result.MaxPlayers = capacity
			result.PasswordProtected = &protected
		}
	}
	running, stopped, starting := 0, 0, 0
	counted := true
	online := make(map[string]struct{})
	for _, w := range worlds {
		if ctx.Err() != nil {
			counted = false
			break
		}
		state, err := s.reader.ReadCurrentWorldState(ctx, id, w.ID)
		switch state.Runtime.State {
		case "stopped", "failed":
			stopped++
			continue
		case "starting":
			starting++
			counted = false
			continue
		case "running":
			// A running server may have lost its startup timestamp during
			// log rotation. Pending telemetry cannot prove it is starting.
			paused := state.Runtime.Paused != nil && *state.Runtime.Paused
			age := s.now().Sub(state.Snapshot.CapturedAt)
			if err != nil || !state.Snapshot.Complete || state.Snapshot.CapturedAt.IsZero() || (!paused && age > 2*time.Minute) || age < -5*time.Second {
				counted = false
				continue
			}
			running++
		default:
			counted = false
			continue
		}
		if masterID != "" && w.ID == masterID {
			if c := state.Snapshot.Cycles; c != nil && *c >= 0 {
				day := *c + 1
				result.Day = &day
			}
			switch state.Snapshot.Season {
			case "spring", "summer", "autumn", "winter":
				result.Season = state.Snapshot.Season
			}
		}
		if !counted {
			continue
		}
		players, err := s.reader.ReadPlayers(ctx, id, w.ID)
		playerAge := s.now().Sub(players.CapturedAt)
		if err != nil || !players.Complete || !players.LocalityKnown || playerAge < -2*time.Second || playerAge > 20*time.Second ||
			players.SessionID == "" || players.SessionID != state.Snapshot.SessionID || players.ShardID == "" || players.ShardID != state.Snapshot.ShardID ||
			players.ProducerInstanceID == "" || players.ProducerInstanceID != state.Snapshot.ProducerInstanceID {
			counted = false
			continue
		}
		for _, p := range players.Players {
			if p.LocalEntity == nil {
				counted = false
				break
			}
			if !*p.LocalEntity {
				continue
			}
			if strings.TrimSpace(p.ID) == "" {
				counted = false
				break
			}
			online[p.ID] = struct{}{}
		}
	}
	switch {
	case running == len(worlds):
		result.Status = "running"
	case running > 0:
		result.Status = "partial"
	case stopped == len(worlds):
		result.Status = "stopped"
	case starting > 0:
		result.Status = "starting"
	}
	if counted {
		n := len(online)
		result.Online = &n
	}
	return result
}
