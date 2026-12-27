package importhandoff

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
)

const Filename = "last_import_code.json"

// Handoff 是写入磁盘的导入码交接记录。
type Handoff struct {
	Code      string `json:"code"`
	ExpiresAt int64  `json:"expires_at"`
	Relay     string `json:"relay"`
	CreatedAt int64  `json:"created_at"`
}

// HandoffPaths 返回交接文件路径：数据目录优先，其次 LOCALAPPDATA。
func HandoffPaths(cfg *config.Config) []string {
	dataDir := ""
	if cfg != nil {
		dataDir = cfg.DataDir
	}
	paths := []string{filepath.Join(dataDir, Filename)}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		paths = append(paths, filepath.Join(local, "TraeMouth", Filename))
	}
	return paths
}

// Write 把导入码交接记录写入所有可用位置，失败的位置跳过。
func Write(cfg *config.Config, code string, expiresAt int64, relay string) {
	payload := Handoff{
		Code:      code,
		ExpiresAt: expiresAt,
		Relay:     relay,
		CreatedAt: time.Now().Unix(),
	}
	body, err := marshalNoEscape(payload)
	if err != nil {
		return
	}
	for _, path := range HandoffPaths(cfg) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			continue
		}
		temp := path + ".tmp"
		if err := os.WriteFile(temp, []byte(body), 0o644); err != nil {
			continue
		}
		if err := os.Rename(temp, path); err != nil {
			_ = os.Remove(temp)
			continue
		}
		_ = os.Chmod(path, 0o600)
	}
}

// Read 返回第一个未过期且带 code 的交接记录；没有则返回 nil。
func Read(cfg *config.Config) *Handoff {
	now := time.Now().Unix()
	for _, path := range HandoffPaths(cfg) {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var parsed any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			continue
		}
		data, ok := parsed.(map[string]any)
		if !ok || data == nil {
			continue
		}
		if asInt64(data["expires_at"]) <= now {
			continue
		}
		code := asString(data["code"])
		if code == "" {
			continue
		}
		return &Handoff{
			Code:      code,
			ExpiresAt: asInt64(data["expires_at"]),
			Relay:     asString(data["relay"]),
			CreatedAt: asInt64(data["created_at"]),
		}
	}
	return nil
}

// Clear 删除交接文件；code 非空时只删除 code 匹配的文件。
func Clear(cfg *config.Config, code string) {
	for _, path := range HandoffPaths(cfg) {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if code != "" {
			data := map[string]any{}
			if raw, err := os.ReadFile(path); err == nil {
				var parsed any
				if json.Unmarshal(raw, &parsed) == nil {
					if m, ok := parsed.(map[string]any); ok {
						data = m
					}
				}
			}
			if existing := asString(data["code"]); existing != "" && existing != code {
				continue
			}
		}
		_ = os.Remove(path)
	}
}

// ClearExpired 删除已过期的交接文件。
func ClearExpired(cfg *config.Config) {
	now := time.Now().Unix()
	for _, path := range HandoffPaths(cfg) {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var parsed any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			continue
		}
		data, ok := parsed.(map[string]any)
		if !ok || data == nil {
			continue
		}
		if asInt64(data["expires_at"]) <= now {
			_ = os.Remove(path)
		}
	}
}

func asInt64(value any) int64 {
	switch v := value.(type) {
	case nil:
		return 0
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
		if f, err := v.Float64(); err == nil {
			return int64(f)
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			return n
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return int64(f)
		}
	case bool:
		if v {
			return 1
		}
	}
	return 0
}

func asString(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case float64:
		if v == float64(int64(v)) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'g', -1, 64)
	case bool:
		if v {
			return "True"
		}
		return "False"
	default:
		return fmt.Sprint(v)
	}
}

func marshalNoEscape(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}
