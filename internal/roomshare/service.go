// Package roomshare manages revocable, expiring room invitations. The public
// response is an explicit allowlist, never a redacted administration object.
package roomshare

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"dont/internal/roomops"
	"dont/internal/rooms"
	"github.com/google/uuid"
	"github.com/jinzhu/gorm"
	"golang.org/x/sync/singleflight"
)

var (
	ErrUnavailable = errors.New("分享链接不存在或已失效")
	ErrConflict    = errors.New("分享设置已变化，请重新打开后再修改")
	ErrInvalid     = errors.New("请检查分享内容、有效期和直连地址")
	ErrKey         = errors.New("分享密钥不可用，请检查存储权限或更换链接")
	ErrBusy        = errors.New("访问人数较多，请稍后重试")
)

type Catalog interface {
	CheckRoomPresence(string) error
	WithRoomPresence(string, func() error) error
	Worlds(string) ([]rooms.World, error)
}

type Details struct {
	Announcement string `json:"announcement"`
	Rules        string `json:"rules"`
	Maintenance  string `json:"maintenance"`
	Host         string `json:"host,omitempty"`
	Port         int    `json:"port,omitempty"`
}

type SaveRequest struct {
	Details
	Revision   string `json:"revision"`
	Rotate     bool   `json:"rotate"`
	ValidHours *int   `json:"validHours,omitempty"`
}

type Settings struct {
	Details
	Active    bool       `json:"active"`
	ReadOnly  bool       `json:"readOnly,omitempty"`
	Revision  string     `json:"revision"`
	Token     string     `json:"token,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

type Public struct {
	Details
	Summary
	ExpiresAt time.Time `json:"expiresAt"`
}

type record struct {
	RoomID       string `gorm:"type:varchar(255);primary_key"`
	Revision     string `gorm:"type:varchar(36);not null"`
	LinkID       string `gorm:"type:varchar(36)"`
	Digest       string `gorm:"type:varchar(64);index"`
	Expires      int64
	Announcement string `gorm:"type:text"`
	Rules        string `gorm:"type:text"`
	Maintenance  string `gorm:"type:text"`
	Host         string
	Port         int
}

type Store struct {
	db    *gorm.DB
	table string
}

func NewStore(db *gorm.DB, prefix string) (*Store, error) {
	store := &Store{db: db, table: strings.TrimSpace(prefix) + "room_shares"}
	return store, db.Table(store.table).AutoMigrate(&record{}).Error
}

// Remove is part of the catalog transaction, including reconciliation at
// startup before HTTP and the in-memory room lifecycle listeners exist.
func (store *Store) Remove(tx *gorm.DB, id string) error {
	return tx.Table(store.table).Where("room_id = ?", id).Delete(&record{}).Error
}

type Service struct {
	*Store
	keyPath string
	catalog Catalog
	reader  Reader
	profile ProfileReader
	now     func() time.Time
	mu      sync.Mutex
	drafts  map[string]string
	cache   map[string]cached
	pending singleflight.Group
	permits chan struct{}
}

func New(store *Store, root string, catalog Catalog, reader Reader, profile ProfileReader) *Service {
	return &Service{
		Store: store, keyPath: filepath.Join(root, "link.key"), catalog: catalog, reader: reader, profile: profile, now: time.Now,
		drafts: make(map[string]string), cache: make(map[string]cached), permits: make(chan struct{}, 2),
	}
}

func createKey(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = file.Write(key)
	if err = errors.Join(err, file.Close()); err != nil {
		_ = os.Remove(path)
	}
	return err
}

// The database stores a random link identity and a lookup digest. Neither the
// database nor the signing key alone contains a usable invitation.
func (s *Service) token(r record, create bool) (string, error) {
	info, err := os.Lstat(s.keyPath)
	if create && os.IsNotExist(err) {
		if createKey(s.keyPath) != nil {
			return "", ErrKey
		}
		info, err = os.Lstat(s.keyPath)
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() != 32 || info.Mode().Perm()&0077 != 0 {
		return "", ErrKey
	}
	key, err := os.ReadFile(s.keyPath)
	if err != nil || len(key) != 32 {
		return "", ErrKey
	}
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "dst-room-share-v1\x00%s\x00%s", r.RoomID, r.LinkID)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func digest(token string) string {
	d := sha256.Sum256([]byte(token))
	return hex.EncodeToString(d[:])
}

func (r record) details() Details {
	return Details{Announcement: r.Announcement, Rules: r.Rules, Maintenance: r.Maintenance, Host: r.Host, Port: r.Port}
}
func (s *Service) settings(r record) Settings {
	v := Settings{Details: r.details(), Revision: r.Revision}
	if r.Expires != 0 {
		expires := time.Unix(r.Expires, 0).UTC()
		v.ExpiresAt = &expires
		if s.now().Before(expires) && r.LinkID != "" {
			if token, err := s.token(r, false); err == nil && digest(token) == r.Digest {
				v.Active = true
				v.Token = token
			}
		}
	}
	return v
}

func (s *Service) lookup(id string) (record, error) {
	var r record
	err := s.db.Table(s.table).Where("room_id = ?", id).Take(&r).Error
	if gorm.IsRecordNotFoundError(err) {
		return record{RoomID: id}, nil
	}
	return r, err
}

func (s *Service) Get(id string) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.lookup(id)
	if err != nil {
		return Settings{}, err
	}
	if r.Revision == "" {
		if err := s.catalog.CheckRoomPresence(id); err != nil {
			return Settings{}, err
		}
		// A draft is valid only for this room lifetime. No DB write or
		// signing key is needed just to open the dialog.
		if s.drafts[id] == "" {
			if len(s.drafts) >= 256 {
				clear(s.drafts)
			}
			s.drafts[id] = uuid.NewString()
		}
		r.Revision = s.drafts[id]
	}
	return s.settings(r), nil
}

var label = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
var tld = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]*$`)

func validAddress(host string, port int) bool {
	if host == "" {
		return port == 0
	}
	if port < 1 || port > 65535 || len(host) > 253 {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if ip.Is4() && (ip.As4()[0] == 0 || ip.As4()[0] >= 224) {
			return false
		}
		return ip.Zone() == "" && ip.IsGlobalUnicast() && !ip.IsLoopback()
	}
	parts := strings.Split(strings.ToLower(host), ".")
	if len(parts) < 2 || parts[len(parts)-1] == "localhost" || !tld.MatchString(parts[len(parts)-1]) {
		return false
	}
	for _, p := range parts {
		if !label.MatchString(p) {
			return false
		}
	}
	return true
}

func validText(v string, n int) bool {
	return utf8.ValidString(v) && utf8.RuneCountInString(v) <= n && !strings.ContainsFunc(v, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' })
}

func (s *Service) Save(id string, request SaveRequest) (Settings, error) {
	if !validText(request.Announcement, 500) || !validText(request.Rules, 1500) || !validText(request.Maintenance, 500) || !validAddress(request.Host, request.Port) || request.Revision == "" || len(request.Revision) > 36 {
		return Settings{}, ErrInvalid
	}
	// Do not let a save race a directory replacement, even on the first
	// publication where there is no database row to compare yet.
	_, release, err := roomops.TryAcquire(context.Background(), id)
	if err != nil {
		return Settings{}, err
	}
	defer release()
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.lookup(id)
	if err != nil {
		return Settings{}, err
	}
	expected := r.Revision
	if expected == "" {
		expected = s.drafts[id]
	} else if err := s.catalog.CheckRoomPresence(id); err != nil {
		return Settings{}, err
	}
	if request.Revision != expected {
		return Settings{}, ErrConflict
	}
	renew := request.Rotate || !s.settings(r).Active
	if (renew && request.ValidHours == nil) || (request.ValidHours != nil && (*request.ValidHours < 1 || *request.ValidHours > 720)) {
		return Settings{}, ErrInvalid
	}
	if renew {
		r.LinkID = uuid.NewString()
		token, err := s.token(r, true)
		if err != nil {
			return Settings{}, err
		}
		r.Digest = digest(token)
	}
	if request.ValidHours != nil {
		r.Expires = s.now().Add(time.Duration(*request.ValidHours) * time.Hour).Unix()
	}
	r.Announcement, r.Rules, r.Maintenance, r.Host, r.Port = request.Announcement, request.Rules, request.Maintenance, request.Host, request.Port
	return s.persist(r)
}

func (s *Service) Revoke(id, revision string) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.lookup(id)
	if err != nil {
		return Settings{}, err
	}
	if r.Revision == "" || r.Revision != revision {
		return Settings{}, ErrConflict
	}
	r.LinkID, r.Digest, r.Expires = "", "", 0
	return s.persist(r)
}

func (s *Service) persist(r record) (Settings, error) {
	old := r.Revision
	r.Revision = uuid.NewString()
	if old == "" {
		if err := s.catalog.WithRoomPresence(r.RoomID, func() error {
			return s.db.Table(s.table).Create(&r).Error
		}); err != nil {
			return Settings{}, err
		}
	} else {
		result := s.db.Table(s.table).Where("room_id = ? AND revision = ?", r.RoomID, old).Updates(map[string]any{
			"revision": r.Revision, "link_id": r.LinkID, "digest": r.Digest, "expires": r.Expires, "announcement": r.Announcement, "rules": r.Rules, "maintenance": r.Maintenance, "host": r.Host, "port": r.Port,
		})
		if result.Error != nil {
			return Settings{}, result.Error
		}
		if result.RowsAffected != 1 {
			return Settings{}, ErrConflict
		}
	}
	delete(s.drafts, r.RoomID)
	delete(s.cache, r.RoomID)
	return s.settings(r), nil
}

// ForgetRoom discards transient state. Persistent links are removed before
// publication or inside the room deletion transaction, never by a late callback.
func (s *Service) ForgetRoom(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cache, id)
	delete(s.drafts, id)
}

func (s *Service) resolve(token string) (record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var r record
	if len(token) != 43 {
		return record{}, ErrUnavailable
	}
	err := s.db.Table(s.table).Where("digest = ? AND expires > ?", digest(token), s.now().Unix()).Take(&r).Error
	if gorm.IsRecordNotFoundError(err) {
		return record{}, ErrUnavailable
	}
	if err != nil {
		return record{}, err
	}
	actual, err := s.token(r, false)
	if err != nil || !hmac.Equal([]byte(actual), []byte(token)) {
		return record{}, ErrUnavailable
	}
	return r, nil
}

func (s *Service) Visit(ctx context.Context, token string) (Public, error) {
	r, err := s.resolve(token)
	if err != nil {
		return Public{}, err
	}
	if err := s.catalog.CheckRoomPresence(r.RoomID); err != nil {
		if errors.Is(err, rooms.ErrRoomNotFound) {
			return Public{}, ErrUnavailable
		}
		return Public{}, err
	}
	status, err := s.summary(ctx, r)
	if err != nil {
		return Public{}, err
	}
	// Rotation, deletion, edits and expiration take effect even while a remote
	// world is still responding. Never cache the public payload or credentials.
	current, err := s.resolve(token)
	if err != nil {
		return Public{}, err
	}
	// A plain edit keeps the same link. Use the latest text and expiry.
	if current.RoomID != r.RoomID || current.LinkID != r.LinkID {
		return Public{}, ErrUnavailable
	}
	return Public{Details: current.details(), Summary: status, ExpiresAt: time.Unix(current.Expires, 0).UTC()}, nil
}
