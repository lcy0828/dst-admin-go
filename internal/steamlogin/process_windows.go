package steamlogin

import (
	"os/exec"
	"time"
)

// ConfigureProcess bounds how long SteamCMD can leave its output pipes open.
func ConfigureProcess(command *exec.Cmd) { command.WaitDelay = time.Second }
