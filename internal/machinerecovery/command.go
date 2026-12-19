package machinerecovery

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

const CommandName = "restore-machine"

// RunRestoreCommand runs before the controller, log capture, updater or
// database initialization. Never accept a password in a process argument.
func RunRestoreCommand(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet(CommandName, flag.ContinueOnError)
	input := flags.String("input", "", "encrypted machine backup")
	output := flags.String("output", "", "new directory (must not exist)")
	key := flags.String("password-file", "", "private recovery password file, or - for stdin")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *input == "" || *output == "" || *key == "" {
		return errors.New("用法: restore-machine -input FILE -output NEW_DIRECTORY -password-file FILE")
	}
	password, err := readPassword(*key)
	if err != nil {
		return err
	}
	f, err := os.Open(*input)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := Restore(ctx, f, password, *output); err != nil {
		return err
	}
	fmt.Println("恢复包已校验并解包。请核对配置路径并从房间备份恢复存档。未启动服务，也未修改原数据。")
	return nil
}

func readPassword(name string) (string, error) {
	file := os.Stdin
	if name != "-" {
		info, err := os.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || (info.Mode().Perm() != 0600 && info.Mode().Perm() != 0400) {
			return "", errors.New("请使用仅自己可读的密码文件（权限 0600 或 0400）")
		}
		file, err = os.Open(name)
		if err != nil {
			return "", err
		}
		defer file.Close()
		opened, err := file.Stat()
		if err != nil || !os.SameFile(info, opened) || opened.Mode() != info.Mode() {
			return "", errors.New("密码文件发生变化，请重新检查")
		}
	}
	data, err := io.ReadAll(io.LimitReader(file, 131))
	if err != nil {
		return "", err
	}
	password := strings.TrimSuffix(string(data), "\n")
	if len(password) < len(data) {
		password = strings.TrimSuffix(password, "\r")
	}
	return password, checkPassword(password)
}
