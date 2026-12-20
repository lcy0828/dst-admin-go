//go:build !darwin && !linux

package moddistribution

import "errors"

func switchModDirectory(stage, live string, exists bool) error {
	return errors.New("当前系统不支持安全替换模组目录")
}
