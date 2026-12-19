// Package backupvault copies verified room backups and encrypted machine
// archives. No storage connection or scheduled scan is needed at startup.
package backupvault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"dont/internal/backupstorage"
	"dont/shared"

	"github.com/google/uuid"
	"github.com/jinzhu/gorm"
)

var (
	ErrInvalid      = errors.New("请核对备份位置、访问凭据和恢复密码")
	ErrChanged      = errors.New("备份设置已变化，请刷新后重试")
	ErrKey          = errors.New("无法读取备份设置，请检查面板备份密钥")
	ErrUnconfigured = errors.New("请先配置备份位置和恢复密码")
	ErrBusy         = errors.New("备份复制任务正在进行或排队，请稍后再试")
	ErrVerify       = errors.New("副本回读校验未通过，请检查目标文件")
	ErrDecode       = errors.New("无法解密房间备份，请检查文件和恢复密码")
	ErrAgent        = errors.New("所选机器未连接、未登记此安装或版本过旧，请检查机器管理")
	ErrBackup       = errors.New("请选择校验通过且包含可恢复存档的房间备份")
	ErrInterrupted  = errors.New("上次任务中断，副本未确认，请核对目标文件后重新复制")
	ErrMachine      = errors.New("无法生成整机备份，请检查数据库、已登记的备份文件和磁盘空间")
)

// Destination is safe to display to an authenticated panel administrator.
// Neither the storage secret nor the recovery password can be read back.
type Destination struct {
	Kind           string `json:"kind"`
	Directory      string `json:"directory,omitempty"`
	Endpoint       string `json:"endpoint,omitempty"`
	Region         string `json:"region,omitempty"`
	Bucket         string `json:"bucket,omitempty"`
	Prefix         string `json:"prefix,omitempty"`
	Username       string `json:"username,omitempty"`
	TargetID       string `json:"targetId,omitempty"`
	InstallationID string `json:"installationId,omitempty"`
}
type Settings struct {
	Destination
	Revision  string `json:"revision"`
	Automatic bool   `json:"automatic"`
}
type Input struct {
	Settings
	Secret   string `json:"secret,omitempty"`
	Password string `json:"password,omitempty"`
}
type View struct {
	Settings
	Configured  bool     `json:"configured"`
	HasPassword bool     `json:"hasPassword"`
	HasSecret   bool     `json:"hasSecret"`
	Records     []Record `json:"records"`
}

type settingsRow struct {
	ID       int    `gorm:"primary_key"`
	Revision string `gorm:"type:char(36);not null"`
	Payload  string `gorm:"type:text;not null"`
}

func (d Destination) identity() string {
	b, _ := json.Marshal(d)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (in Input) sameStorage(other Input) bool {
	return in.Destination == other.Destination && in.Secret == other.Secret && in.Password == other.Password
}

func (in Input) storage() backupstorage.Config {
	return backupstorage.Config{Kind: in.Kind, Directory: in.Directory, Endpoint: in.Endpoint, Region: in.Region, Bucket: in.Bucket, Prefix: in.Prefix, Username: in.Username, Secret: in.Secret}
}

func validPassword(password string) bool {
	return len(password) >= 12 && len(password) <= 128 && strings.TrimSpace(password) == password && !strings.ContainsAny(password, "\x00\r\n")
}

func (s *Service) validate(in Input) error {
	if !validPassword(in.Password) || len(in.Secret) > 1024 || strings.ContainsAny(in.Secret, "\x00\r\n") {
		return ErrInvalid
	}
	for _, v := range []string{in.Directory, in.Endpoint, in.Region, in.Bucket, in.Prefix, in.Username, in.TargetID, in.InstallationID} {
		if strings.TrimSpace(v) != v || strings.ContainsAny(v, "\x00\r\n") || len(v) > 1024 {
			return ErrInvalid
		}
	}
	if in.Kind == "agent" {
		if in.Destination != (Destination{Kind: "agent", TargetID: in.TargetID, InstallationID: in.InstallationID}) || in.Secret != "" || !strings.HasPrefix(in.TargetID, "agent:") || in.InstallationID == "" {
			return ErrInvalid
		}
		if s.remote == nil || !s.remote.available(in.Destination) {
			return ErrAgent
		}
		return nil
	}
	if in.TargetID != "" || in.InstallationID != "" || in.Kind != "local" && (in.Secret == "" || in.Username == "") || backupstorage.Validate(in.storage()) != nil {
		return ErrInvalid
	}
	return nil
}

// The database contains only ciphertext. Keep its key in the protected
// backup volume so a database export alone never exposes cloud credentials.
func (s *Service) key(create bool) (cipher.AEAD, error) {
	dir := filepath.Join(s.root, ".vault")
	if create {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, ErrKey
		}
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, ErrKey
	}
	path := filepath.Join(dir, "key")
	info, err = os.Lstat(path)
	if os.IsNotExist(err) && create {
		raw := make([]byte, 32)
		if _, err = rand.Read(raw); err != nil {
			return nil, ErrKey
		}
		if err = shared.WritePrivateFile(path, raw); err != nil {
			return nil, ErrKey
		}
		info, err = os.Lstat(path)
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != 32 {
		return nil, ErrKey
	}
	key, err := os.ReadFile(path)
	if err != nil || len(key) != 32 {
		return nil, ErrKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrKey
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (s *Service) settings() (Input, error) {
	var row settingsRow
	err := s.db.Table(s.settingsTable).Where("id = ?", 1).First(&row).Error
	if gorm.IsRecordNotFoundError(err) {
		return Input{Settings: Settings{Revision: "0"}}, nil
	}
	if err != nil {
		return Input{}, err
	}
	a, err := s.key(false)
	if err != nil {
		return Input{}, ErrKey
	}
	raw, err := base64.StdEncoding.DecodeString(row.Payload)
	if err != nil {
		return Input{}, ErrKey
	}
	plain, err := a.Open(nil, nil, raw, []byte("backup-vault:"+row.Revision))
	var v Input
	if err != nil || json.Unmarshal(plain, &v) != nil || v.Revision != row.Revision || !validPassword(v.Password) {
		return Input{}, ErrKey
	}
	return v, nil
}

func (s *Service) Update(in Input) (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before, err := s.settings()
	if err != nil {
		return View{}, err
	}
	if in.Revision != before.Revision {
		return View{}, ErrChanged
	}
	if in.Password == "" {
		in.Password = before.Password
	}
	if in.Secret == "" && in.Destination == before.Destination {
		in.Secret = before.Secret
	}
	// A queued or in-progress copy is bound to the displayed destination
	// and password. Changing just the automatic switch affects future jobs.
	if len(s.active) != 0 && !in.sameStorage(before) {
		return View{}, ErrBusy
	}
	// A disconnected or removed Agent must not block turning copying off.
	disabling := !in.Automatic && before.Automatic && in.sameStorage(before)
	if !disabling {
		err = s.validate(in)
	}
	if err != nil {
		return View{}, err
	}
	a, err := s.key(before.Revision == "0")
	if err != nil {
		return View{}, err
	}
	in.Revision = uuid.NewString()
	plain, err := json.Marshal(in)
	if err != nil {
		return View{}, ErrInvalid
	}
	raw := a.Seal(nil, nil, plain, []byte("backup-vault:"+in.Revision))
	row := settingsRow{ID: 1, Revision: in.Revision, Payload: base64.StdEncoding.EncodeToString(raw)}
	if before.Revision == "0" {
		err = s.db.Table(s.settingsTable).Create(&row).Error
	} else {
		result := s.db.Table(s.settingsTable).Where("id = ? AND revision = ?", 1, before.Revision).Updates(map[string]any{"revision": row.Revision, "payload": row.Payload})
		err = result.Error
		if err == nil && result.RowsAffected != 1 {
			return View{}, ErrChanged
		}
	}
	if err != nil {
		return View{}, err
	}
	return s.view(in)
}

func (s *Service) View() (View, error) {
	in, err := s.settings()
	if err != nil {
		return View{}, err
	}
	return s.view(in)
}

func (s *Service) view(in Input) (View, error) {
	view := View{Settings: in.Settings, Configured: in.Kind != "", HasSecret: in.Secret != "", HasPassword: in.Password != "", Records: []Record{}}
	if !view.Configured {
		return view, nil
	}
	err := s.db.Table(s.recordsTable).Where("destination = ?", in.identity()).Order("created_at desc").Limit(100).Find(&view.Records).Error
	return view, err
}
