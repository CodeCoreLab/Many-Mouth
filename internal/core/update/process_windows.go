//go:build windows

package update

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32                     = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcess              = kernel32.NewProc("OpenProcess")
	procGetExitCodeProcess       = kernel32.NewProc("GetExitCodeProcess")
	procCloseHandle              = kernel32.NewProc("CloseHandle")
	procWaitForSingleObject      = kernel32.NewProc("WaitForSingleObject")
	procCreateToolhelp32Snapshot = kernel32.NewProc("CreateToolhelp32Snapshot")
	procProcess32FirstW          = kernel32.NewProc("Process32FirstW")
	procProcess32NextW           = kernel32.NewProc("Process32NextW")
)

type processEntry32W struct {
	Size            uint32
	Usage           uint32
	ProcessID       uint32
	DefaultHeapID   uintptr
	ModuleID        uint32
	Threads         uint32
	ParentProcessID uint32
	PriClassBase    int32
	Flags           uint32
	ExeFile         [260]uint16
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	handle, _, _ := procOpenProcess.Call(0x1000, 0, uintptr(uint32(pid)))
	if handle == 0 {
		return false
	}
	defer procCloseHandle.Call(handle)
	var code uint32
	r1, _, _ := procGetExitCodeProcess.Call(handle, uintptr(unsafe.Pointer(&code)))
	if r1 == 0 {
		return false
	}
	return code == 259
}

func waitForExitPlatform(pid int, timeout time.Duration) {
	if pid <= 0 {
		return
	}
	handle, _, _ := procOpenProcess.Call(0x00100000, 0, uintptr(uint32(pid)))
	if handle != 0 {
		millis := uint32(timeout / time.Millisecond)
		procWaitForSingleObject.Call(handle, uintptr(millis))
		procCloseHandle.Call(handle)
		return
	}
	time.Sleep(3 * time.Second)
}

func winProcessTable() (map[int][]int, map[int]bool) {
	children := map[int][]int{}
	alive := map[int]bool{}
	snapshot, _, _ := procCreateToolhelp32Snapshot.Call(0x2, 0)
	if snapshot == 0 || snapshot == ^uintptr(0) {
		return children, alive
	}
	defer procCloseHandle.Call(snapshot)
	var entry processEntry32W
	entry.Size = uint32(unsafe.Sizeof(entry))
	r1, _, _ := procProcess32FirstW.Call(snapshot, uintptr(unsafe.Pointer(&entry)))
	if r1 == 0 {
		return children, alive
	}
	for {
		pid := int(entry.ProcessID)
		ppid := int(entry.ParentProcessID)
		alive[pid] = true
		children[ppid] = append(children[ppid], pid)
		r, _, _ := procProcess32NextW.Call(snapshot, uintptr(unsafe.Pointer(&entry)))
		if r == 0 {
			break
		}
	}
	return children, alive
}

// winDescendants 返回 rootPID 及其仍存活的全部后代。
func winDescendants(rootPID int) []int {
	children, alive := winProcessTable()
	result := []int{}
	stack := []int{rootPID}
	seen := map[int]bool{rootPID: true}
	for len(stack) > 0 {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if alive[current] {
			result = append(result, current)
		}
		for _, child := range children[current] {
			if !seen[child] && alive[child] {
				seen[child] = true
				stack = append(stack, child)
			}
		}
	}
	return result
}

// stopServerPlatform 结束旧服务及其后代，但排除当前更新辅助进程自身，
// 避免 taskkill /T 把辅助进程一起杀掉导致更新中断。
func stopServerPlatform(pid int, logPath string) {
	if pid <= 0 {
		return
	}
	exclude := map[int]bool{os.Getpid(): true}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		all := winDescendants(pid)
		targets := make([]int, 0, len(all))
		for _, p := range all {
			if !exclude[p] {
				targets = append(targets, p)
			}
		}
		if len(targets) == 0 {
			break
		}
		// 先结束根进程，避免主进程在清理过程中又拉起新 worker
		sort.SliceStable(targets, func(i, j int) bool {
			return targets[i] == pid && targets[j] != pid
		})
		for _, target := range targets {
			if proc, err := os.FindProcess(target); err == nil {
				_ = proc.Kill()
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	WaitForExit(pid, 90*time.Second)
	Log(logPath, fmt.Sprintf("stopped process tree pid=%d", pid))
}

func detachedSysProcAttr() *syscall.SysProcAttr {
	// DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW
	return &syscall.SysProcAttr{CreationFlags: 0x08000008 | 0x00000200}
}

func restartSystemdService() error {
	return errors.New("systemd restart is only available on Linux")
}
