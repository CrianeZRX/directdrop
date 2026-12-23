//go:build !darwin

package main

import (
	"fmt"
	"os"
)

func runShell() {
	fmt.Fprintln(os.Stderr, "用法: directdrop engine")
	os.Exit(2)
}
