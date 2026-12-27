//go:build !windows

package main

// spawnTrayHelper 非 Windows 平台没有安装器托盘宿主。
func spawnTrayHelper(string) {}
