package app

import "syscall"

func noTerminal() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }
