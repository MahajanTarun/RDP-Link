package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"time"
)

// exitWithParent ends this process once pid is gone, so a window that quits
// or crashes can never leave the screen shared with nobody aware of it.
func exitWithParent(pid int) {
	for processAlive(pid) {
		time.Sleep(time.Second)
	}
	fmt.Fprintln(os.Stderr, "parent closed; sharing stopped")
	os.Exit(0)
}

func processAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	defer p.Release()
	if runtime.GOOS == "windows" {
		return true // FindProcess already failed if it is gone
	}
	err = p.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}
