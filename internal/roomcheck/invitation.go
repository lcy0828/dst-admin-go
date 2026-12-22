package roomcheck

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"dont/internal/chatlogs"
	"dont/internal/roomops"
	"dont/internal/rooms"
	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

type Invitation struct {
	AttemptID  string    `json:"attemptId"`
	Code       string    `json:"code"`
	ExpiresAt  time.Time `json:"expiresAt"`
	verifiedAt *time.Time
}

type chatReader interface {
	List(context.Context, string, chatlogs.Filter) (chatlogs.List, error)
}

type Invitations struct {
	catalog chatlogs.RoomCatalog
	chat    chatReader
	mu      sync.Mutex
	active  map[string]Invitation
	pending singleflight.Group
	permits chan struct{}
	now     func() time.Time
}

var invitationPlayerID = regexp.MustCompile(`^KU_[A-Za-z0-9_-]{3,64}$`)
var ErrInvitationLimit = errors.New("暂不支持超过 16 个世界的房间试连")
var ErrInvitationBusy = errors.New("验证请求较多，请稍后重试")

func NewInvitations(catalog chatlogs.RoomCatalog, chat chatReader) *Invitations {
	return &Invitations{catalog: catalog, chat: chat, active: make(map[string]Invitation), now: time.Now, permits: make(chan struct{}, 2)}
}

func (s *Invitations) ForgetRoom(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, id)
}

func (s *Invitations) Create(id string) (Invitation, error) {
	_, release, err := roomops.TryAcquire(context.Background(), id)
	if err != nil {
		return Invitation{}, err
	}
	defer release()
	s.mu.Lock()
	defer s.mu.Unlock()
	room, err := s.catalog.Room(id)
	if err != nil {
		return Invitation{}, err
	}
	if room.WorldCount > maxWorlds {
		return Invitation{}, ErrInvitationLimit
	}
	if !room.Managed {
		return Invitation{}, rooms.ErrRoomNotFound
	}
	now := s.now().UTC()
	for k, v := range s.active {
		if !v.ExpiresAt.After(now) {
			delete(s.active, k)
		}
	}
	if len(s.active) >= 128 && s.active[id].Code == "" {
		return Invitation{}, ErrInvitationBusy
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		return Invitation{}, err
	}
	invitation := Invitation{AttemptID: uuid.NewString(), Code: "DST-" + strings.ToUpper(hex.EncodeToString(raw)), ExpiresAt: now.Add(10 * time.Minute)}
	s.active[id] = invitation
	return invitation, nil
}

func (s *Invitations) External(ctx context.Context, id string) Item {
	item := Item{Code: "external", Title: "好友试连", Status: Unknown, Message: "尚未验证外网加入。", Advice: "请朋友用其他网络进入游戏，并在公屏发送本次验证码，随后重新检查。", Action: "share"}
	s.mu.Lock()
	v, ok := s.active[id]
	s.mu.Unlock()
	if !ok || !s.now().Before(v.ExpiresAt) {
		return item
	}
	// A public attempt ID lets another tab detect replacement without
	// disclosing the chat code or any player identity in the report.
	item.AttemptID = v.AttemptID
	if v.verifiedAt == nil {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		result := s.pending.DoChan(id+"\x00"+v.Code, func() (any, error) {
			select {
			case s.permits <- struct{}{}:
				defer func() { <-s.permits }()
			default:
				return nil, ErrInvitationBusy
			}
			read, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			// A fresh random code proves receipt after issuance. Game clock timestamps
			// drift on paused servers, so record observation time, not estimated log time.
			room, err := s.catalog.Room(id)
			if err != nil || !room.Managed || room.WorldCount > maxWorlds {
				return nil, ErrInvitationLimit
			}
			entries, err := s.chat.List(read, id, chatlogs.Filter{Kind: chatlogs.KindSay, Query: v.Code, Limit: 50})
			if err != nil {
				return nil, err
			}
			for _, entry := range entries.Items {
				if entry.Kind != chatlogs.KindSay || !invitationPlayerID.MatchString(entry.PlayerID) || entry.Content != v.Code {
					continue
				}
				now := s.now().UTC()
				s.mu.Lock()
				if current := s.active[id]; current.Code == v.Code && now.Before(current.ExpiresAt) {
					current.verifiedAt = &now
					s.active[id] = current
				}
				s.mu.Unlock()
				return nil, nil
			}
			if entries.Partial || entries.AvailableWorlds == 0 {
				return nil, chatlogs.ErrRoomNotManaged
			}
			return nil, nil
		})
		select {
		case <-ctx.Done():
			return item
		case outcome := <-result:
			if outcome.Err != nil {
				item.Message = "暂时无法读取完整公屏，试连结果还未确认。"
				item.Advice = "请确认世界已启动并记录聊天，稍后重新检查。"
				return item
			}
		}
	}
	s.mu.Lock()
	current := s.active[id]
	s.mu.Unlock()
	if current.Code != v.Code || !s.now().Before(current.ExpiresAt) {
		item.AttemptID = ""
		return item
	}
	if current.verifiedAt == nil {
		item.Message = "正在等待朋友在游戏公屏发送本次验证码。"
		return item
	}
	item.Status = Pass
	item.ObservedAt = current.verifiedAt
	item.Message = "已在游戏公屏收到本次验证码。"
	item.Advice = "请向朋友确认是否使用外部网络。面板无法识别对方网络，也无法保证其他人都能加入。"
	return item
}
