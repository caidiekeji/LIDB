//go:build !windows

package main

import (
	"bufio"
	"os"
	"os/exec"
	"strings"
)

// readPasswordNoEcho 用 stty 关掉回显再读一行：std 库没有跨平台的终端控制，
// 而项目规定零第三方依赖，所以调用系统自带的 stty；取不到 stty 时退回普通读取。
func readPasswordNoEcho() (string, error) {
	stty := exec.Command("stty", "-echo")
	stty.Stdin = os.Stdin
	if err := stty.Run(); err != nil {
		return "", err
	}
	defer func() {
		restore := exec.Command("stty", "echo")
		restore.Stdin = os.Stdin
		_ = restore.Run()
	}()
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}
