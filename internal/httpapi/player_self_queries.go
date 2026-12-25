package httpapi

import (
	"context"
	"errors"
	"time"

	"dont/internal/playeractivity"
	"dont/internal/players"
	"dont/internal/playerself"
	"dont/internal/rooms"
	"dont/shared"
	"github.com/gin-gonic/gin"
)

// Resolve the player from the verified link, never a caller-supplied name.
// A revoke or room replacement during a slow Runtime read suppresses the result.
func (h *PlayerSelfHandler) personal(c *gin.Context, in playerSelfRequest, room, actor string) {
	before, err := h.Service.Status(room, actor)
	if err != nil {
		selfFailure(c, err)
		return
	}
	if !before.Settings.Enabled {
		selfFailure(c, playerself.ErrDisabled)
		return
	}
	if before.Binding == nil {
		selfFailure(c, playerself.ErrUnbound)
		return
	}
	select {
	case h.reads <- struct{}{}:
		defer func() { <-h.reads }()
	default:
		selfFailure(c, playerself.ErrBusy)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 16*time.Second)
	defer cancel()
	player := before.Binding.PlayerID
	var result any
	var inventory shared.PlayerInventory
	switch in.Action {
	case "profile":
		syncErr := h.Players.SyncPassivePlayers(ctx, room)
		value, e := h.Players.PlayerSnapshot(room, player)
		data := gin.H{"binding": before.Binding}
		switch {
		case errors.Is(e, players.ErrPlayerNotFound):
			// Chat may reach the panel before the first player snapshot.
		case e != nil || value.ID != player || value.RoomID != room:
			err = playerself.ErrUnavailable
		default:
			if syncErr != nil {
				unconfirmOfflinePlayer(&value)
			}
			value.NetID, value.SessionID = "", ""
			data["player"] = value
		}
		result = data
	case "inventory":
		q := shared.PlayerInventoryRequest{PlayerID: player, Source: "auto"}
		if in.SourceID != nil {
			q.Source = "save"
			q.SourceID = *in.SourceID
		}
		inventory, err = h.Players.Inventory(ctx, room, selfText(in.WorldID), q)
		if err == nil && (inventory.PlayerID != player || inventory.RoomID != room || q.SourceID != "" && (q.SourceID != inventory.SourceID || inventory.WorldID != *in.WorldID || inventory.Source != "save")) {
			selfFailure(c, playerself.ErrUnavailable)
			return
		}
		result = inventory
	case "activity", "deaths":
		days := 7
		if in.Days != nil {
			days = *in.Days
		}
		result, err = h.history(room, player, days, in.Action == "deaths")
	}
	after, checkErr := h.Service.Status(room, actor)
	if checkErr != nil || after.Settings != before.Settings || after.Binding == nil || after.Binding.ID != before.Binding.ID {
		selfFailure(c, playerself.ErrConflict)
		return
	}
	if err != nil && in.Action == "inventory" {
		inventoryFailure(c, inventory, err)
		return
	}
	selfResponse(c, result, err)
}

type personalEvent struct {
	Kind      string    `json:"kind"`
	At        time.Time `json:"at"`
	WorldName string    `json:"worldName"`
	Prefab    string    `json:"prefab,omitempty"`
	Count     int       `json:"count,omitempty"`
}

type personalHistory struct {
	HasMore bool            `json:"hasMore"`
	Days    int             `json:"days"`
	Partial bool            `json:"partial"`
	Enabled bool            `json:"enabled"`
	Items   []personalEvent `json:"items"`
}

func (h *PlayerSelfHandler) history(room, player string, days int, deaths bool) (personalHistory, error) {
	out := personalHistory{Days: days, Items: []personalEvent{}}
	settings, err := h.Activity.Settings(room)
	if err != nil {
		return out, err
	}
	out.Enabled = settings.Enabled
	now := time.Now().UTC()
	q := playeractivity.Query{UserID: player, From: now.Add(-time.Duration(days) * 24 * time.Hour), To: now, Limit: 20}
	if deaths {
		q.Kind = "player.death"
	}
	page, err := h.Activity.PersonalEvents(room, q)
	if err != nil {
		return out, err
	}
	out.HasMore = page.HasMore
	out.Partial = days > settings.RetentionDays || !settings.Enabled
	for _, coverage := range page.Coverage {
		if !coverage.Complete || coverage.LegacyUnknown {
			out.Partial = true
		}
	}
	for _, e := range page.Items {
		if e.UserID != player || e.RoomID != room || e.Kind == "position" || deaths && e.Kind != "player.death" {
			continue
		}
		if len(out.Items) == 20 {
			out.HasMore = true
			break
		}
		world, _ := rooms.DecodeID(e.WorldID)
		prefab, _ := e.Fields["targetPrefab"].(string)
		count, _ := e.Fields["count"].(float64)
		if e.Kind == "combat.attack" || e.Kind == "combat.received" {
			count, _ = e.Fields["hits"].(float64)
		}
		out.Items = append(out.Items, personalEvent{Kind: e.Kind, At: e.OccurredAt, WorldName: world, Prefab: prefab, Count: int(count)})
	}
	return out, nil
}
