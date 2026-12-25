package authn

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"dont/internal/roomaccess"
	"github.com/jinzhu/gorm"
	"golang.org/x/crypto/bcrypt"
)

const (
	RoleOwner     = "owner"
	RoleAdmin     = "admin"
	RoleModerator = "moderator"
	RoleViewer    = "viewer"
)

var (
	ErrMemberInvalid  = errors.New("invalid member")
	ErrMemberNotFound = errors.New("member not found")
	ErrMemberConflict = errors.New("member name or revision conflict")
)

type Access struct {
	Role        string   `json:"role"`
	RoomIDs     []string `json:"roomIds"`
	Permissions []string `json:"permissions"`
}

// Only the original administrator from the auth table is the owner. A stored
// member cannot gain owner privileges by changing the role in its permissions.
func (a Admin) IsOwner() bool { return a.owner && a.ID > 0 }

func (a Admin) Access() Access {
	if a.IsOwner() {
		return Access{Role: RoleOwner, RoomIDs: []string{}, Permissions: []string{}}
	}
	return Access{Role: a.access.Role, RoomIDs: slices.Clone(a.access.RoomIDs), Permissions: slices.Clone(a.access.Permissions)}
}

type Member struct {
	ID       int    `json:"id"`
	Username string `json:"username"`
	Access
	Disabled bool  `json:"disabled"`
	Revision int64 `json:"revision"`
}

type MemberInput struct {
	Username string `json:"username"`
	Password string `json:"password,omitempty"`
	Access
	Disabled bool  `json:"disabled"`
	Revision int64 `json:"revision"`
}

// Keep delegated identities out of auth. An older server must still see exactly
// one administrator and must never accept a delegated session as an owner.
type memberRecord struct {
	ID          int    `gorm:"primary_key;auto_increment"`
	Username    string `gorm:"type:varchar(128);not null"`
	UsernameKey string `gorm:"type:varchar(128);not null;unique_index"`
	Password    string `gorm:"type:varchar(255);not null" json:"-"`
	AccessJSON  string `gorm:"type:text;not null"`
	Disabled    bool   `gorm:"not null"`
	Revision    int64  `gorm:"not null"`
}

func validKeys(keys []string, limit int) bool {
	if len(keys) > limit {
		return false
	}
	seen := make(map[string]bool, len(keys))
	for _, key := range keys {
		if key == "" || len(key) > 512 || strings.TrimSpace(key) != key || strings.IndexFunc(key, unicode.IsControl) >= 0 || seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

func (a Access) valid(allowNoRooms bool) bool {
	return (a.Role == RoleAdmin || a.Role == RoleModerator || a.Role == RoleViewer) &&
		(allowNoRooms || len(a.RoomIDs) > 0) && validKeys(a.RoomIDs, 64) &&
		len(a.Permissions) > 0 && validKeys(a.Permissions, 512)
}

func (row memberRecord) member() (Member, error) {
	var access Access
	if row.ID <= 0 || row.Revision <= 0 || json.Unmarshal([]byte(row.AccessJSON), &access) != nil || !access.valid(row.Disabled) {
		return Member{}, ErrMemberInvalid
	}
	return Member{ID: row.ID, Username: row.Username, Access: access, Disabled: row.Disabled, Revision: row.Revision}, nil
}

func (s *Service) loadMember(db *gorm.DB, id int) (memberRecord, error) {
	var row memberRecord
	err := db.Table(s.memberTable).Where("id = ?", id).First(&row).Error
	if gorm.IsRecordNotFoundError(err) {
		return memberRecord{}, ErrMemberNotFound
	}
	return row, err
}

func (row memberRecord) admin() (Admin, error) {
	member, err := row.member()
	if err != nil || member.Disabled {
		return Admin{}, ErrInvalidSession
	}
	return Admin{ID: row.ID, Username: row.Username, Password: row.Password, access: member.Access, revision: member.Revision}, nil
}

func (s *Service) Member(id int) (Member, error) {
	row, err := s.loadMember(s.db, id)
	if err != nil {
		return Member{}, err
	}
	return row.member()
}

func (s *Service) ListMembers() ([]Member, error) {
	owner, err := s.Administrator()
	if err != nil {
		return nil, err
	}
	var rows []memberRecord
	if err := s.db.Table(s.memberTable).Select("id, username, access_json, disabled, revision").Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	result := make([]Member, 0, len(rows)+1)
	result = append(result, Member{ID: owner.ID, Username: owner.Username, Access: owner.Access()})
	for _, row := range rows {
		member, err := row.member()
		if err != nil {
			return nil, err
		}
		result = append(result, member)
	}
	return result, nil
}

func (s *Service) CreateMember(input MemberInput) (Member, error) {
	if input.Revision != 0 {
		return Member{}, ErrMemberInvalid
	}
	return s.saveMember(0, input)
}

func (s *Service) UpdateMember(id int, input MemberInput) (Member, error) {
	if id <= 0 || input.Revision < 1 {
		return Member{}, ErrMemberInvalid
	}
	return s.saveMember(id, input)
}

func (s *Service) saveMember(id int, input MemberInput) (Member, error) {
	input.Username = strings.TrimSpace(input.Username)
	if input.Username == "" || utf8.RuneCountInString(input.Username) > 128 ||
		strings.IndexFunc(input.Username, unicode.IsControl) >= 0 || !input.Access.valid(false) {
		return Member{}, ErrMemberInvalid
	}
	permissions, err := roomaccess.Normalize(input.Role, input.Permissions)
	if err != nil {
		return Member{}, ErrMemberInvalid
	}
	input.Permissions = permissions
	data, err := json.Marshal(input.Access)
	if err != nil {
		return Member{}, ErrMemberInvalid
	}
	row := memberRecord{
		Username: input.Username, UsernameKey: strings.ToLower(input.Username),
		AccessJSON: string(data), Disabled: input.Disabled, Revision: input.Revision + 1,
	}
	if id == 0 || input.Password != "" {
		if err := checkPassword(input.Password, s.PasswordPolicy()); err != nil {
			return Member{}, err
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(input.Password), s.bcryptCost)
		if err != nil {
			return Member{}, err
		}
		row.Password = string(hash)
	}

	// Hashing stays outside the SQLite write transaction. Check the latest
	// revision and username inside it, just before publishing the change.
	err = s.db.Transaction(func(tx *gorm.DB) error {
		var owner Admin
		if err := tx.Table(s.adminTable).Select("id, username").First(&owner).Error; err != nil {
			if gorm.IsRecordNotFoundError(err) {
				return ErrSetupRequired
			}
			return err
		}
		if owner.ID == id || owner.ID <= 0 {
			return ErrMemberInvalid
		}
		if strings.EqualFold(owner.Username, row.Username) {
			return ErrMemberConflict
		}
		var count int
		if err := tx.Table(s.memberTable).Where("username_key = ? AND id <> ?", row.UsernameKey, id).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return ErrMemberConflict
		}
		if id == 0 {
			// Start after the original owner even on installations where its
			// ID isn't 1. AUTOINCREMENT keeps deleted IDs out of circulation.
			var seq int
			if err := tx.Raw("SELECT COALESCE(MAX(seq), 0) FROM sqlite_sequence WHERE name = ? COLLATE NOCASE", s.memberTable).Row().Scan(&seq); err != nil {
				return err
			}
			row.ID = max(seq, owner.ID) + 1
			if row.ID <= 0 {
				return ErrMemberInvalid
			}
			return tx.Table(s.memberTable).Create(&row).Error
		}
		row.ID = id
		changes := map[string]interface{}{
			"username": row.Username, "username_key": row.UsernameKey,
			"access_json": row.AccessJSON, "disabled": row.Disabled, "revision": row.Revision,
		}
		if row.Password != "" {
			changes["password"] = row.Password
		}
		return s.changeMember(tx, id, input.Revision, changes)
	})
	if err != nil {
		return Member{}, err
	}
	return row.member()
}

func (s *Service) DeleteMember(id int, revision int64) error {
	if id <= 0 || revision < 1 {
		return ErrMemberInvalid
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		return s.changeMember(tx, id, revision, nil)
	})
}

// changeMember applies an optimistic write, or deletes the account if changes
// is nil. Revocation and the policy change always commit together.
func (s *Service) changeMember(tx *gorm.DB, id int, revision int64, changes map[string]interface{}) error {
	query := tx.Table(s.memberTable).Where("id = ? AND revision = ?", id, revision)
	var result *gorm.DB
	if changes == nil {
		result = query.Delete(&memberRecord{})
	} else {
		result = query.Updates(changes)
	}
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		if _, err := s.loadMember(tx, id); err != nil {
			return err
		}
		return ErrMemberConflict
	}
	return tx.Table(s.sessionTable).Where("admin_id = ?", id).Delete(&Session{}).Error
}

// RemoveRoomGrants participates in the room removal/replacement transaction.
// A different room subsequently created in the same directory cannot inherit
// the old grant. A member who loses the final room must be re-enabled explicitly.
func (s *Service) RemoveRoomGrants(tx *gorm.DB, roomID string) error {
	var rows []memberRecord
	if err := tx.Table(s.memberTable).Select("id, access_json, disabled, revision").Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		member, err := row.member()
		if err != nil {
			return fmt.Errorf("decode member %d grants: %w", row.ID, err)
		}
		i := slices.Index(member.RoomIDs, roomID)
		if i < 0 {
			continue
		}
		member.RoomIDs = slices.Delete(member.RoomIDs, i, i+1)
		data, err := json.Marshal(member.Access)
		if err != nil {
			return err
		}
		if err := s.changeMember(tx, row.ID, row.Revision, map[string]interface{}{
			"access_json": string(data), "disabled": row.Disabled || len(member.RoomIDs) == 0, "revision": row.Revision + 1,
		}); err != nil {
			return err
		}
	}
	return nil
}
