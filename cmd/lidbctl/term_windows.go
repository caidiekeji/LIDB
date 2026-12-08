//go:build windows

package main

import "fmt"

// readPasswordNoEcho 在 Windows 上暂不实现（要改控制台模式，超出这个 CLI 的范围）。
// 返回错误让调用方退回「明文读取 + 提示」，而不是假装关了回显。
func readPasswordNoEcho() (string, error) {
	return "", fmt.Errorf("no echo-off support on windows")
}
