// Package machinerecovery exports an encrypted controller backup and provides
// offline, non-destructive extraction into a fresh directory.
package machinerecovery

import (
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"filippo.io/age"
)

// This caps the memory for a passphrase derivation at about 128 MiB, including
// when reading a file whose header specifies an excessive work factor.
const workFactor = 17

var ErrPassword = errors.New("恢复密码需为 12 至 128 字节，不能有首尾空白、换行或空字符")

func checkPassword(value string) error {
	if len(value) < 12 || len(value) > 128 || !utf8.ValidString(value) || strings.TrimSpace(value) != value || strings.ContainsAny(value, "\r\n\x00") {
		return ErrPassword
	}
	return nil
}

// Encrypt returns a streaming age writer. Close it only after all source data
// has been written successfully, and check its return value.
func Encrypt(dst io.Writer, password string) (io.WriteCloser, error) {
	if err := checkPassword(password); err != nil {
		return nil, err
	}
	recipient, err := age.NewScryptRecipient(password)
	if err != nil {
		return nil, err
	}
	recipient.SetWorkFactor(workFactor)
	return age.Encrypt(dst, recipient)
}

// Decrypt authenticates the header. The caller must also read through EOF to
// authenticate the final chunk before publishing any data.
func Decrypt(src io.Reader, password string) (io.Reader, error) {
	if err := checkPassword(password); err != nil {
		return nil, err
	}
	identity, err := age.NewScryptIdentity(password)
	if err != nil {
		return nil, err
	}
	identity.SetMaxWorkFactor(workFactor)
	reader, err := age.Decrypt(src, identity)
	if err != nil {
		return nil, errors.New("恢复密码错误或加密文件无效")
	}
	return reader, nil
}
