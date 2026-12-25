package authn

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jinzhu/gorm"
	"golang.org/x/crypto/bcrypt"
)

const (
	SessionCookieName = "dst_admin_session"
	ContextAdminKey   = "dst_admin.admin"
	ContextSessionKey = "dst_admin.session"
	MinPasswordLength = 6
)

var (
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrSetupComplete      = errors.New("setup is already complete")
	ErrSetupRequired      = errors.New("initial setup is required")
	ErrInvalidSession     = errors.New("invalid session")
	ErrWeakPassword       = fmt.Errorf("password must contain at least %d characters", MinPasswordLength)
	ErrPasswordComplexity = errors.New("password does not satisfy the configured complexity policy")
	ErrPasswordTooLong    = errors.New("password must not exceed 72 bytes")
	ErrPasswordUnchanged  = errors.New("new password must differ from current password")
	ErrOnboardingStep     = errors.New("invalid onboarding step")
)

type Admin struct {
	owner    bool
	access   Access
	revision int64
	ID       int    `gorm:"primary_key" json:"id"`
	Username string `gorm:"type:varchar(128);unique_index;not null" json:"username"`
	Password string `gorm:"column:password;type:varchar(255);not null" json:"-"`
	// Empty on upgraded installations: only newly created administrators enter
	// the wizard automatically. This is UI progress, never game readiness.
	OnboardingStep string `gorm:"type:varchar(32)" json:"-"`
}

func (Admin) TableName() string { return "auth" }

type Session struct {
	// Zero identifies the original owner, including sessions predating members.
	MemberRevision int64     `gorm:"not null;default:0" json:"-"`
	ID             int       `gorm:"primary_key" json:"-"`
	TokenHash      string    `gorm:"type:char(64);unique_index;not null" json:"-"`
	CSRFToken      string    `gorm:"type:varchar(64);not null" json:"-"`
	AdminID        int       `gorm:"index;not null" json:"-"`
	ExpiresAt      time.Time `gorm:"index;not null" json:"expiresAt"`
	CreatedAt      time.Time `json:"createdAt"`
	LastSeenAt     time.Time `gorm:"index" json:"-"`
	IPAddress      string    `gorm:"type:varchar(64)" json:"-"`
	UserAgent      string    `gorm:"type:varchar(512)" json:"-"`
	SessionOnly    bool      `gorm:"not null;default:false" json:"-"`
}

func (Session) TableName() string { return "admin_session" }

type AuthenticatedSession struct {
	Admin     Admin
	Session   Session
	CSRFToken string
}

type Service struct {
	db           *gorm.DB
	now          func() time.Time
	sessionTTL   time.Duration
	bcryptCost   int
	adminTable   string
	memberTable  string
	sessionTable string
	policy       func() PasswordPolicy
}

type PasswordPolicy struct {
	MinimumLength     int
	RequireComplexity bool
	SessionTTL        time.Duration
}

func NewService(db *gorm.DB) *Service {
	return &Service{
		db:           db,
		now:          time.Now,
		sessionTTL:   24 * time.Hour,
		bcryptCost:   bcrypt.DefaultCost,
		adminTable:   "auth",
		memberTable:  "auth_member",
		sessionTable: "admin_session",
		policy: func() PasswordPolicy {
			return PasswordPolicy{MinimumLength: MinPasswordLength, SessionTTL: 24 * time.Hour}
		},
	}
}

func (s *Service) SetPolicyProvider(provider func() PasswordPolicy) {
	if provider != nil {
		s.policy = provider
	}
}

func (s *Service) PasswordPolicy() PasswordPolicy {
	policy := s.policy()
	if policy.MinimumLength < MinPasswordLength || policy.MinimumLength > 20 {
		policy.MinimumLength = MinPasswordLength
	}
	if policy.SessionTTL < 5*time.Minute || policy.SessionTTL > 24*time.Hour {
		policy.SessionTTL = 24 * time.Hour
	}
	return policy
}

var tablePrefixPattern = regexp.MustCompile(`^[A-Za-z0-9_]*$`)

func NewServiceWithTablePrefix(db *gorm.DB, prefix string) (*Service, error) {
	if !tablePrefixPattern.MatchString(prefix) {
		return nil, fmt.Errorf("invalid database table prefix %q", prefix)
	}
	service := NewService(db)
	service.adminTable = prefix + "auth"
	service.memberTable = prefix + "auth_member"
	service.sessionTable = prefix + "admin_session"
	return service, nil
}

func (s *Service) Migrate() error {
	if s.db == nil {
		return errors.New("auth database is nil")
	}
	if err := s.admins().AutoMigrate(&Admin{}).Error; err != nil {
		return fmt.Errorf("migrate admin table: %w", err)
	}
	if err := s.db.Table(s.memberTable).AutoMigrate(&memberRecord{}).Error; err != nil {
		return fmt.Errorf("migrate members: %w", err)
	}
	if err := s.sessions().AutoMigrate(&Session{}).Error; err != nil {
		return fmt.Errorf("migrate auth tables: %w", err)
	}

	var admins []Admin
	if err := s.admins().Find(&admins).Error; err != nil {
		return fmt.Errorf("load admins for password migration: %w", err)
	}
	if len(admins) > 1 {
		return fmt.Errorf("expected at most one owner record, found %d", len(admins))
	}
	for _, admin := range admins {
		if _, err := bcrypt.Cost([]byte(admin.Password)); err == nil {
			continue
		}
		if admin.Password == "" {
			return fmt.Errorf("admin %q has an empty legacy password", admin.Username)
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(admin.Password), s.bcryptCost)
		if err != nil {
			return fmt.Errorf("hash legacy password for %q: %w", admin.Username, err)
		}
		if err := s.admins().Where("id = ?", admin.ID).
			UpdateColumn("password", string(hash)).Error; err != nil {
			return fmt.Errorf("store migrated password for %q: %w", admin.Username, err)
		}
	}
	return s.deleteExpiredSessions()
}

func (s *Service) SetupRequired() (bool, error) {
	var count int
	if err := s.admins().Count(&count).Error; err != nil {
		return false, err
	}
	return count == 0, nil
}

func (s *Service) Setup(username, password, ipAddress, userAgent string) (*AuthenticatedSession, string, error) {
	return s.SetupWithRemember(username, password, ipAddress, userAgent, true)
}

func (s *Service) SetupWithRemember(username, password, ipAddress, userAgent string, remember bool) (*AuthenticatedSession, string, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, "", ErrInvalidCredentials
	}
	if err := checkPassword(password, s.PasswordPolicy()); err != nil {
		return nil, "", err
	}

	tx := s.db.Begin()
	if tx.Error != nil {
		return nil, "", tx.Error
	}
	defer func() {
		if recoverValue := recover(); recoverValue != nil {
			tx.Rollback()
			panic(recoverValue)
		}
	}()

	var count int
	if err := tx.Table(s.adminTable).Count(&count).Error; err != nil {
		tx.Rollback()
		return nil, "", err
	}
	if count != 0 {
		tx.Rollback()
		return nil, "", ErrSetupComplete
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), s.bcryptCost)
	if err != nil {
		tx.Rollback()
		return nil, "", err
	}
	// A fixed primary key makes concurrent first-run setup attempts converge on
	// one database-enforced winner, even when they use different usernames.
	admin := Admin{owner: true, ID: 1, Username: username, Password: string(hash), OnboardingStep: "deployment"}
	if err := tx.Table(s.adminTable).Create(&admin).Error; err != nil {
		tx.Rollback()
		return nil, "", err
	}
	if err := tx.Commit().Error; err != nil {
		return nil, "", err
	}
	return s.createSessionWithRemember(admin, ipAddress, userAgent, remember)
}

func (s *Service) Login(username, password, ipAddress, userAgent string) (*AuthenticatedSession, string, error) {
	return s.LoginWithRemember(username, password, ipAddress, userAgent, true)
}

func (s *Service) LoginWithRemember(username, password, ipAddress, userAgent string, remember bool) (*AuthenticatedSession, string, error) {
	required, err := s.SetupRequired()
	if err != nil {
		return nil, "", err
	}
	if required {
		return nil, "", ErrSetupRequired
	}

	username = strings.TrimSpace(username)
	var admin Admin
	err = s.admins().Where("username = ?", username).First(&admin).Error
	switch {
	case gorm.IsRecordNotFoundError(err):
		var row memberRecord
		err = s.db.Table(s.memberTable).Where("username_key = ? AND username = ?", strings.ToLower(username), username).First(&row).Error
		if gorm.IsRecordNotFoundError(err) {
			return nil, "", ErrInvalidCredentials
		}
		if err != nil {
			return nil, "", err
		}
		admin, err = row.admin()
		if err != nil {
			return nil, "", ErrInvalidCredentials
		}
	case err != nil:
		return nil, "", err
	default:
		admin.owner = true
	}
	if bcrypt.CompareHashAndPassword([]byte(admin.Password), []byte(password)) != nil {
		return nil, "", ErrInvalidCredentials
	}
	return s.createSessionWithRemember(admin, ipAddress, userAgent, remember)
}

func (s *Service) Authenticate(rawToken string) (*AuthenticatedSession, error) {
	if rawToken == "" {
		return nil, ErrInvalidSession
	}
	var session Session
	if err := s.sessions().Where("token_hash = ?", digest(rawToken)).First(&session).Error; err != nil {
		if gorm.IsRecordNotFoundError(err) {
			return nil, ErrInvalidSession
		}
		return nil, err
	}
	now := s.now()
	policy := s.PasswordPolicy()
	lastSeen := session.LastSeenAt
	if lastSeen.IsZero() {
		lastSeen = session.CreatedAt
	}
	if !session.ExpiresAt.After(now) || now.Sub(lastSeen) > policy.SessionTTL {
		_ = s.sessions().Where("id = ?", session.ID).Delete(&Session{}).Error
		return nil, ErrInvalidSession
	}
	session.LastSeenAt = now
	session.ExpiresAt = now.Add(policy.SessionTTL)
	result := s.sessions().Where("id = ? AND token_hash = ?", session.ID, session.TokenHash).Updates(map[string]interface{}{
		"last_seen_at": session.LastSeenAt,
		"expires_at":   session.ExpiresAt,
	})
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected != 1 || session.AdminID <= 0 {
		return nil, ErrInvalidSession
	}
	var admin Admin
	if session.MemberRevision == 0 {
		if err := s.admins().First(&admin, session.AdminID).Error; err != nil {
			return nil, ErrInvalidSession
		}
		admin.owner = true
	} else {
		row, err := s.loadMember(s.db, session.AdminID)
		if err != nil || row.Revision != session.MemberRevision {
			return nil, ErrInvalidSession
		}
		admin, err = row.admin()
		if err != nil {
			return nil, err
		}
	}
	return &AuthenticatedSession{Admin: admin, Session: session}, nil
}

func (s *Service) CSRFMatches(session Session, csrfToken string) bool {
	return subtle.ConstantTimeCompare([]byte(session.CSRFToken), []byte(csrfToken)) == 1
}

// Administrator resolves the existing single administrator for an authenticated
// automation identity. It never invents an account or creates a login session.
func (s *Service) Administrator() (Admin, error) {
	var admins []Admin
	if err := s.admins().Limit(2).Find(&admins).Error; err != nil {
		return Admin{}, err
	}
	if len(admins) != 1 {
		return Admin{}, ErrInvalidSession
	}
	admins[0].owner = true
	return admins[0], nil
}

func (s *Service) AdministratorByID(id int) (Admin, error) {
	if id == 0 {
		return s.Administrator()
	} // Existing API tokens predate owner binding.
	var admin Admin
	err := s.admins().Where("id = ?", id).First(&admin).Error
	if gorm.IsRecordNotFoundError(err) {
		row, err := s.loadMember(s.db, id)
		if err != nil {
			return Admin{}, ErrInvalidSession
		}
		return row.admin()
	}
	if err != nil {
		return Admin{}, ErrInvalidSession
	}
	admin.owner = true
	return admin, nil
}

func (s *Service) Logout(rawToken string) error {
	if rawToken == "" {
		return nil
	}
	return s.sessions().Where("token_hash = ?", digest(rawToken)).Delete(&Session{}).Error
}

func (s *Service) ChangePassword(adminID int, currentPassword, newPassword string) error {
	if err := checkPassword(newPassword, s.PasswordPolicy()); err != nil {
		return err
	}
	if adminID <= 0 {
		return ErrInvalidSession
	}
	admin, err := s.AdministratorByID(adminID)
	if err != nil {
		return err
	}
	if bcrypt.CompareHashAndPassword([]byte(admin.Password), []byte(currentPassword)) != nil {
		return ErrInvalidCredentials
	}
	if bcrypt.CompareHashAndPassword([]byte(admin.Password), []byte(newPassword)) == nil {
		return ErrPasswordUnchanged
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), s.bcryptCost)
	if err != nil {
		return err
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		if !admin.IsOwner() {
			return s.changeMember(tx, adminID, admin.revision, map[string]interface{}{
				"password": string(hash), "revision": admin.revision + 1,
			})
		}
		result := tx.Table(s.adminTable).Where("id = ? AND password = ?", adminID, admin.Password).UpdateColumn("password", string(hash))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrInvalidCredentials
		}
		return tx.Table(s.sessionTable).Where("admin_id = ?", adminID).Delete(&Session{}).Error
	})
}

func (s *Service) createSessionWithRemember(admin Admin, ipAddress, userAgent string, remember bool) (*AuthenticatedSession, string, error) {
	rawToken, err := secureToken()
	if err != nil {
		return nil, "", err
	}
	csrfToken, err := secureToken()
	if err != nil {
		return nil, "", err
	}
	now := s.now()
	policy := s.PasswordPolicy()
	session := Session{
		TokenHash:      digest(rawToken),
		CSRFToken:      csrfToken,
		AdminID:        admin.ID,
		MemberRevision: admin.revision,
		ExpiresAt:      now.Add(policy.SessionTTL),
		CreatedAt:      now,
		LastSeenAt:     now,
		IPAddress:      truncate(ipAddress, 64),
		UserAgent:      truncate(userAgent, 512),
		SessionOnly:    !remember,
	}
	// A password reset or policy update may have finished during bcrypt.
	// Recheck the credential and publish the session in one transaction.
	err = s.db.Transaction(func(tx *gorm.DB) error {
		var count int
		query := tx.Table(s.adminTable)
		if !admin.IsOwner() {
			query = tx.Table(s.memberTable).Where("revision = ? AND disabled = ?", admin.revision, false)
		}
		if err := query.Where("id = ? AND password = ?", admin.ID, admin.Password).Count(&count).Error; err != nil {
			return err
		}
		if count != 1 {
			return ErrInvalidCredentials
		}
		return tx.Table(s.sessionTable).Create(&session).Error
	})
	if err != nil {
		return nil, "", err
	}
	return &AuthenticatedSession{Admin: admin, Session: session, CSRFToken: csrfToken}, rawToken, nil
}

func (s *Service) deleteExpiredSessions() error {
	return s.sessions().Where("expires_at <= ?", s.now()).Delete(&Session{}).Error
}

func (s *Service) admins() *gorm.DB {
	return s.db.Table(s.adminTable)
}

func (s *Service) sessions() *gorm.DB {
	return s.db.Table(s.sessionTable)
}

func checkNewPassword(password string) error {
	return checkPassword(password, PasswordPolicy{MinimumLength: MinPasswordLength, SessionTTL: 24 * time.Hour})
}

func checkPassword(password string, policy PasswordPolicy) error {
	if len([]rune(password)) < policy.MinimumLength {
		return ErrWeakPassword
	}
	if len([]byte(password)) > 72 {
		return ErrPasswordTooLong
	}
	if policy.RequireComplexity {
		var lower, upper, digit, symbol bool
		for _, character := range password {
			switch {
			case character >= 'a' && character <= 'z':
				lower = true
			case character >= 'A' && character <= 'Z':
				upper = true
			case character >= '0' && character <= '9':
				digit = true
			default:
				symbol = true
			}
		}
		if !lower || !upper || !digit || !symbol {
			return ErrPasswordComplexity
		}
	}
	return nil
}

func secureToken() (string, error) {
	buffer := make([]byte, 32)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func truncate(value string, max int) string {
	if len(value) <= max {
		return value
	}
	return value[:max]
}
