package runtime

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DefaultVersion 是版本文件缺失或为空时的兜底版本号。
const DefaultVersion = "0.1"

// Version 是当前网关版本号，启动时由 main 从磁盘 VERSION 文件加载。
var Version = DefaultVersion

// LoadVersion 读取 root/VERSION 中的版本号；缺失或为空时回退到默认版本。
func LoadVersion(root string) string {
	if root != "" {
		if raw, err := os.ReadFile(filepath.Join(root, "VERSION")); err == nil {
			text := strings.TrimSpace(strings.TrimPrefix(string(raw), "\uFEFF"))
			if text != "" {
				return text
			}
		}
	}
	return DefaultVersion
}

// Info 保存当前进程实例的只读元信息。
type Info struct {
	BootID    string
	StartedAt time.Time
	PID       int
	Version   string
}

// NewInfo 创建实例信息，boot_id 每次启动随机生成。
func NewInfo() *Info {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		for i := range buf {
			buf[i] = byte(time.Now().UnixNano() >> (i % 8))
		}
	}
	return &Info{
		BootID:    hex.EncodeToString(buf),
		StartedAt: time.Now(),
		PID:       os.Getpid(),
		Version:   Version,
	}
}

// Uptime 返回启动至今的秒数。
func (i *Info) Uptime() int64 {
	if i == nil {
		return 0
	}
	sec := int64(time.Since(i.StartedAt).Seconds())
	if sec < 0 {
		return 0
	}
	return sec
}
