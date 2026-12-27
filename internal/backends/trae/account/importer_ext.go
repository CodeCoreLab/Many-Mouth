package account

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha512"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/config"
	"github.com/many-mouth/many-mouth/internal/core/security"
	"github.com/many-mouth/many-mouth/internal/core/storage"
)

const (
	StorageKey       = "iCubeAuthInfo://icube.cloudide"
	ServerDataKey    = "iCubeServerData://icube.cloudide"
	DefaultClientID  = config.TraeDefaultClientID
	DefaultAuthHost  = config.TraeDefaultAuthHost
	FlatImportSource = "json_import"
)

// 存储容器固定盐，与 importer.py 一致。
var (
	salt1 = []byte{82, 9, 106, 213, 48, 54, 165, 56, 191, 64, 163, 158, 129, 243, 215, 251, 124, 227, 57, 130, 155, 47, 255, 135, 52, 142, 67, 68, 196, 222, 233, 203, 84, 123, 148, 50, 166, 194, 35, 61, 238, 76, 149, 11, 66, 250, 195, 78, 8, 46, 161, 102, 40, 217, 36, 178, 118, 91, 162, 73, 109, 139, 209, 37}
	salt2 = []byte{31, 221, 168, 51, 136, 7, 199, 49, 177, 18, 16, 89, 39, 128, 236, 95, 96, 81, 127, 169, 25, 181, 74, 13, 45, 229, 122, 159, 147, 201, 156, 239, 160, 224, 59, 77, 174, 42, 245, 176, 200, 235, 187, 60, 131, 83, 153, 97, 23, 43, 4, 126, 186, 119, 214, 38, 225, 105, 20, 99, 85, 33, 12, 125}
	salt3 = []byte{191, 192, 216, 250, 122, 246, 220, 97, 31, 254, 98, 27, 8, 72, 71, 176, 135, 99, 96, 18, 127, 101, 203, 104, 211, 102, 191, 125, 37, 72, 150, 156, 51, 229, 121, 35, 17, 153, 141, 177, 110, 131, 150, 128, 172, 255, 254, 6, 18, 140, 55, 62, 236, 249, 135, 64, 135, 12, 117, 4, 89, 149, 168, 209}
	salt4 = []byte{246, 204, 26, 232, 232, 70, 129, 109, 223, 146, 169, 242, 23, 241, 105, 145, 50, 196, 165, 42, 254, 120, 3, 54, 244, 207, 209, 85, 53, 6, 138, 106, 175, 148, 31, 204, 186, 186, 165, 182, 87, 142, 49, 10, 39, 110, 26, 154, 86, 56, 173, 125, 18, 64, 198, 225, 99, 99, 83, 82, 191, 134, 76, 170}
)

func xorBytes(a, b []byte) []byte {
	out := make([]byte, len(a))
	for i := range a {
		if i < len(b) {
			out[i] = a[i] ^ b[i]
		}
	}
	return out
}

func pkcs7Unpad(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return data, nil
	}
	pad := int(data[len(data)-1])
	if pad < 1 || pad > 16 || pad > len(data) {
		return nil, errors.New("invalid PKCS#7 padding")
	}
	for i := len(data) - pad; i < len(data); i++ {
		if int(data[i]) != pad {
			return nil, errors.New("invalid PKCS#7 padding")
		}
	}
	return data[:len(data)-pad], nil
}

// DecryptStorageValue 解密 Trae 客户端 storage.json 的 tc 容器。
func DecryptStorageValue(value string) (string, error) {
	buffer, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		// 兼容 URL 字母表与无填充
		if out, err2 := decodeAnyBase64(value); err2 == nil {
			buffer = out
		} else {
			return "", errors.New("credential blob is not valid base64")
		}
	}
	if len(buffer) < 38+16 {
		return "", errors.New("credential blob is truncated")
	}
	header := buffer[:6]
	randomBytes := buffer[6:38]
	ciphertext := buffer[38:]
	var salt []byte
	if string(header[:2]) == "tc" && string(header[2:6]) == string([]byte{5, 16, 0, 0}) {
		salt = xorBytes(salt1, salt2)
	} else if string(header) == string([]byte{18, 57, 32, 32, 2, 3}) {
		salt = xorBytes(salt3, salt4)
	} else {
		return "", fmt.Errorf("unsupported credential container: %x", header)
	}
	first := sha512.Sum512(randomBytes)
	second := sha512.New()
	second.Write(first[:])
	second.Write(salt)
	final := second.Sum(nil)
	block, err := aes.NewCipher(final[:16])
	if err != nil {
		return "", err
	}
	if len(ciphertext)%aes.BlockSize != 0 {
		return "", errors.New("credential ciphertext length invalid")
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, final[16:32]).CryptBlocks(plain, ciphertext)
	if len(plain) < 64 {
		return "", errors.New("credential payload truncated")
	}
	storedHash := plain[:64]
	body, err := pkcs7Unpad(plain[64:])
	if err != nil {
		return "", err
	}
	check := sha512.Sum512(body)
	if string(check[:]) != string(storedHash) {
		return "", errors.New("credential hash check failed")
	}
	return string(body), nil
}

func decodeAnyBase64(value string) ([]byte, error) {
	v := strings.TrimSpace(value)
	if rem := len(v) % 4; rem != 0 {
		v += strings.Repeat("=", 4-rem)
	}
	if out, err := base64.URLEncoding.DecodeString(v); err == nil {
		return out, nil
	}
	if out, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(v, "=")); err == nil {
		return out, nil
	}
	return base64.StdEncoding.DecodeString(v)
}

func decodeAuthValue(value string) (map[string]any, error) {
	if value == "" {
		return nil, errors.New("credential value is empty")
	}
	raw := value
	if !strings.HasPrefix(strings.TrimLeft(value, " \t\r\n"), "{") {
		decrypted, err := DecryptStorageValue(value)
		if err != nil {
			return nil, err
		}
		raw = decrypted
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return nil, errors.New("credential payload is not valid JSON")
	}
	if data == nil {
		return nil, errors.New("credential payload is not an object")
	}
	return data, nil
}

// NormalizeTimestamp 将秒/毫秒/数字字符串统一为秒时间戳。
func NormalizeTimestamp(value any) int64 {
	if value == nil {
		return 0
	}
	var f float64
	switch v := value.(type) {
	case float64:
		f = v
	case int:
		f = float64(v)
	case int64:
		f = float64(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			f = float64(n)
		} else if x, err := v.Float64(); err == nil {
			f = x
		}
	case string:
		v = strings.TrimSpace(v)
		if v == "" {
			return 0
		}
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			f = n
		} else if t, err := time.Parse(time.RFC3339, v); err == nil {
			return t.Unix()
		} else {
			return 0
		}
	default:
		return 0
	}
	if f <= 0 {
		return 0
	}
	if f > 1e11 {
		return int64(f / 1000)
	}
	return int64(f)
}

// ImportedAccount 是导入流程的中间结果，参考 models.py。
type ImportedAccount struct {
	Profile ManualAccount
	Tokens  TokenBundle
	Device  DeviceProfile
}

// ParseAuth 解析 auth 字典为账号信息，参考 importer.py parse_auth。
func ParseAuth(auth map[string]any, storage map[string]any, edition, defaultClientID, defaultHost string, device *DeviceProfile, appVersion, ideVersion, ideVersionCode, source string) (*ImportedAccount, error) {
	if edition == "" {
		edition = "cn"
	}
	if defaultClientID == "" {
		defaultClientID = DefaultClientID
	}
	if defaultHost == "" {
		defaultHost = DefaultAuthHost
	}
	def := config.DefaultTraeProfile()
	if appVersion == "" {
		appVersion = def.LoginAppVersion
	}
	if ideVersion == "" {
		ideVersion = def.IDEVersion
	}
	if ideVersionCode == "" {
		ideVersionCode = def.IDEVersionCode
	}
	token := strings.TrimSpace(firstNonEmptyStr(auth["token"], auth["Token"]))
	if token == "" {
		return nil, errors.New("credential payload has no access token")
	}
	refresh := strings.TrimSpace(firstNonEmptyStr(auth["refreshToken"], auth["RefreshToken"]))
	userID := strings.TrimSpace(firstNonEmptyStr(auth["userId"], auth["UserID"]))
	if userID == "" {
		userID = security.JWTUserID(token)
	}
	if userID == "" {
		return nil, errors.New("credential payload has no user id")
	}
	account, _ := auth["account"].(map[string]any)
	username := strings.TrimSpace(firstNonEmptyStr(account["username"], account["screenName"], account["name"]))
	avatar := strings.TrimSpace(firstNonEmptyStr(account["avatar_url"], account["avatarUrl"]))
	host := strings.TrimRight(strings.TrimSpace(firstNonEmptyStr(auth["host"], defaultHost)), "/")
	if host == "" || strings.Contains(host, "mchost.guru") {
		host = defaultHost
	}
	clientID := strings.TrimSpace(firstNonEmptyStr(auth["clientID"], auth["ClientID"], auth["clientId"], defaultClientID))
	fusion, _ := auth["uidFusionInfo"].(map[string]any)
	webID := strings.TrimSpace(firstNonEmptyStr(fusion["newUid"], userID))
	tokenExp := NormalizeTimestamp(firstNonZero(auth["expiredAt"], auth["TokenExpireAt"]))
	refreshExp := NormalizeTimestamp(firstNonZero(auth["refreshExpiredAt"], auth["RefreshExpireAt"]))
	if device == nil {
		d := BuildDevice(appVersion, ideVersion, ideVersionCode, webID, "")
		device = &d
	} else if device.WebID == "" {
		device.WebID = webID
	}
	plan := ExtractStoragePlan(storage)
	return &ImportedAccount{
		Profile: ManualAccount{
			UserID: userID, Username: username, AvatarURL: avatar, Edition: edition,
			Host: host, ClientID: clientID, Plan: plan, Source: source,
			Token: token, RefreshToken: refresh, TokenExpiresAt: tokenExp, RefreshExpiresAt: refreshExp,
			Device: device,
		},
		Tokens: TokenBundle{Token: token, RefreshToken: refresh, TokenExpiresAt: tokenExp, RefreshExpiresAt: refreshExp},
		Device: *device,
	}, nil
}

func firstNonZero(values ...any) any {
	for _, v := range values {
		if v != nil && v != "" {
			return v
		}
	}
	return nil
}

// ExtractStoragePlan 从 storage.json 的 server data 中提取套餐名。
func ExtractStoragePlan(storage map[string]any) string {
	raw, ok := storage[ServerDataKey]
	if !ok || raw == nil {
		return ""
	}
	var data map[string]any
	if s, ok := raw.(string); ok {
		if json.Unmarshal([]byte(s), &data) != nil {
			return ""
		}
	} else if m, ok := raw.(map[string]any); ok {
		data = m
	} else {
		return ""
	}
	entitlement, _ := data["entitlementInfo"].(map[string]any)
	for _, key := range []string{"identityStr", "identity_name", "identityName"} {
		if v := strValue(entitlement[key]); v != "" {
			return v
		}
	}
	return ""
}

// ReadStorageFile 读取 storage.json，路径可以是文件或 User 目录。
func ReadStorageFile(path string) (map[string]any, error) {
	storagePath := path
	if info, err := os.Stat(storagePath); err == nil && info.IsDir() {
		storagePath = filepath.Join(storagePath, "globalStorage", "storage.json")
	}
	raw, err := os.ReadFile(storagePath)
	if err != nil {
		return nil, fmt.Errorf("storage.json not found: %s", storagePath)
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil || data == nil {
		return nil, fmt.Errorf("cannot read storage.json: %w", err)
	}
	return data, nil
}

// ImportFromStorage 从 storage.json 内容导入账号。
func ImportFromStorage(storage map[string]any, edition, defaultClientID, defaultHost, appVersion, ideVersion, ideVersionCode, source string) (*ImportedAccount, error) {
	raw, ok := storage[StorageKey]
	if !ok || raw == nil {
		return nil, fmt.Errorf("%s not found in storage.json", StorageKey)
	}
	s, ok := raw.(string)
	if !ok {
		return nil, errors.New("credential value is not a string")
	}
	auth, err := decodeAuthValue(s)
	if err != nil {
		return nil, err
	}
	return ParseAuth(auth, storage, edition, defaultClientID, defaultHost, nil, appVersion, ideVersion, ideVersionCode, source)
}

// ImportFromPath 从本地 Trae 客户端 User 目录或 storage.json 导入。
func ImportFromPath(path, edition, defaultClientID, defaultHost, appVersion, ideVersion, ideVersionCode, source string) (*ImportedAccount, error) {
	storage, err := ReadStorageFile(path)
	if err != nil {
		return nil, err
	}
	return ImportFromStorage(storage, edition, defaultClientID, defaultHost, appVersion, ideVersion, ideVersionCode, source)
}

// ImportFromEncryptedValue 从加密容器或明文 JSON 字符串导入。
func ImportFromEncryptedValue(value, edition, defaultClientID, defaultHost, appVersion, ideVersion, ideVersionCode, source string) (*ImportedAccount, error) {
	auth, err := decodeAuthValue(value)
	if err != nil {
		return nil, err
	}
	return ParseAuth(auth, nil, edition, defaultClientID, defaultHost, nil, appVersion, ideVersion, ideVersionCode, source)
}

// CandidateUserDirs 返回本机 Trae 客户端候选目录 (edition, dir)。
func CandidateUserDirs() [][2]string {
	home, _ := os.UserHomeDir()
	var base string
	switch runtime.GOOS {
	case "windows":
		base = os.Getenv("APPDATA")
		if base == "" {
			base = filepath.Join(home, "AppData", "Roaming")
		}
	case "darwin":
		base = filepath.Join(home, "Library", "Application Support")
	default:
		base = os.Getenv("XDG_CONFIG_HOME")
		if base == "" {
			base = filepath.Join(home, ".config")
		}
	}
	candidates := [][2]string{
		{"cn", filepath.Join(base, "Trae CN", "User")},
		{"solo", filepath.Join(base, "TRAE SOLO CN", "User")},
		{"sg", filepath.Join(base, "Trae", "User")},
		{"solo-sg", filepath.Join(base, "TRAE SOLO", "User")},
	}
	var out [][2]string
	for _, item := range candidates {
		if _, err := os.Stat(item[1]); err == nil {
			out = append(out, item)
		}
	}
	return out
}

// LocalAccount 是本地发现的账号。
type LocalAccount struct {
	Edition     string
	StoragePath string
	Account     *ImportedAccount
}

// DiscoverLocalAccounts 扫描本机所有可读的 Trae 安装。
func DiscoverLocalAccounts(appVersion, ideVersion, ideVersionCode string) []LocalAccount {
	var found []LocalAccount
	for _, item := range CandidateUserDirs() {
		edition, userDir := item[0], item[1]
		storagePath := filepath.Join(userDir, "globalStorage", "storage.json")
		if _, err := os.Stat(storagePath); err != nil {
			continue
		}
		storage, err := ReadStorageFile(storagePath)
		if err != nil {
			continue
		}
		if _, ok := storage[StorageKey]; !ok {
			continue
		}
		acct, err := ImportFromStorage(storage, edition, DefaultClientID, DefaultAuthHost, appVersion, ideVersion, ideVersionCode, "local_import")
		if err != nil {
			continue
		}
		found = append(found, LocalAccount{Edition: edition, StoragePath: storagePath, Account: acct})
	}
	return found
}

// FlatImportAccounts 从扁平导出 JSON 取出账号数组。
func FlatImportAccounts(data any) ([]any, error) {
	var items []any
	switch v := data.(type) {
	case map[string]any:
		arr, ok := v["accounts"].([]any)
		if !ok {
			return nil, errors.New("JSON 格式不正确：accounts 必须是数组")
		}
		items = arr
	case []any:
		items = v
	default:
		return nil, errors.New("JSON 格式不正确：需要 accounts 数组")
	}
	if len(items) == 0 {
		return nil, errors.New("JSON 中没有账号")
	}
	return items, nil
}

// ParseFlatAccount 解析扁平导出 JSON 单条账号，返回（账号, 是否真实设备）。
func ParseFlatAccount(item any, appVersion, ideVersion, ideVersionCode string) (*ImportedAccount, bool, error) {
	m, ok := item.(map[string]any)
	if !ok {
		return nil, false, errors.New("账号条目不是对象")
	}
	token := strings.TrimSpace(firstNonEmptyStr(m["access"], m["token"], m["access_token"]))
	if token == "" {
		return nil, false, errors.New("缺少 access token")
	}
	refresh := strings.TrimSpace(firstNonEmptyStr(m["refresh"], m["refresh_token"]))
	userID := strings.TrimSpace(firstNonEmptyStr(m["uid"], m["user_id"], m["userId"]))
	if userID == "" {
		userID = security.JWTUserID(token)
	}
	if userID == "" {
		return nil, false, errors.New("缺少用户 ID")
	}
	username := strings.TrimSpace(firstNonEmptyStr(m["accountId"], m["username"]))
	host := strings.TrimRight(strings.TrimSpace(firstNonEmptyStr(m["host"], m["authHost"], DefaultAuthHost)), "/")
	if host == "" || strings.Contains(host, "mchost.guru") {
		host = DefaultAuthHost
	}
	clientID := strings.TrimSpace(firstNonEmptyStr(m["clientId"], m["client_id"]))
	tokenExp := NormalizeTimestamp(firstNonZero(m["expires"], m["expiresAt"], m["expiredAt"]))
	refreshExp := NormalizeTimestamp(firstNonZero(m["refreshExpires"], m["refreshExpiredAt"]))
	osInfo := strings.TrimSpace(strValue(m["osInfo"]))
	osVersion := strings.TrimSpace(strValue(m["osVersion"]))
	osVersionName := strings.TrimSpace(strValue(m["osVersionName"]))
	brand := strings.TrimSpace(strValue(m["deviceBrand"]))
	publicKey := strings.TrimSpace(strValue(m["devicePublicKey"]))
	privateKey := strings.TrimSpace(strValue(m["devicePrivateKey"]))
	realDevice := strings.TrimSpace(strValue(m["machineId"])) != "" &&
		strings.TrimSpace(strValue(m["deviceId"])) != "" && publicKey != "" && privateKey != ""
	devType := osInfo
	if strings.Contains(strings.ToLower(osInfo), "win") {
		devType = "windows"
	} else if devType == "" {
		devType = "windows"
	}
	manufacturer := ""
	if brand != "" {
		manufacturer = strings.Fields(brand)[0]
	}
	device := NormalizeDevice(&DeviceProfile{
		MachineID:          strings.TrimSpace(strValue(m["machineId"])),
		DeviceID:           strings.TrimSpace(strValue(m["deviceId"])),
		Brand:              brand,
		DeviceModel:        brand,
		DeviceManufacturer: manufacturer,
		CPU:                strings.TrimSpace(strValue(m["deviceCPU"])),
		CPUManufacturer:    strings.TrimSpace(strValue(m["deviceCPU"])),
		DeviceType:         devType,
		OSName:             firstNonEmpty(strings.ToLower(osInfo), "windows"),
		OSVersion:          firstNonEmpty(osVersionName, osVersion),
		OSRelease:          osVersion,
		OSKernel:           osVersion,
		WebID:              userID,
		PublicKey:          publicKey,
		PrivateKeyPEM:      privateKey,
	}, appVersion, ideVersion, ideVersionCode)
	return &ImportedAccount{
		Profile: ManualAccount{
			UserID: userID, Username: username, Edition: "cn", Host: host, ClientID: clientID,
			Source: FlatImportSource, Token: token, RefreshToken: refresh,
			TokenExpiresAt: tokenExp, RefreshExpiresAt: refreshExp, Device: &device,
		},
		Tokens: TokenBundle{Token: token, RefreshToken: refresh, TokenExpiresAt: tokenExp, RefreshExpiresAt: refreshExp},
		Device: device,
	}, realDevice, nil
}

// AddImported 写入导入账号（按 user_id 去重），参考 store.py add_imported。
func (s *Store) AddImported(ctx context.Context, imported *ImportedAccount, label, actor string, replaceDevice bool) (*AccountRecord, bool, error) {
	if imported == nil {
		return nil, false, errors.New("trae: nil imported account")
	}
	profile := imported.Profile
	if strings.TrimSpace(profile.UserID) == "" {
		return nil, false, errors.New("account has no user id")
	}
	if strings.TrimSpace(profile.Token) == "" {
		return nil, false, errors.New("account has no access token")
	}
	if s.codec == nil {
		return nil, false, errors.New("trae: secret box unavailable")
	}
	db, err := s.writer()
	if err != nil {
		return nil, false, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().Unix()
	edition := profile.Edition
	if edition == "" {
		edition = "cn"
	}
	host := profile.Host
	if host == "" {
		host = DefaultAuthHost
	}
	source := profile.Source
	if source == "" {
		source = "manual"
	}
	var existingID string
	err = tx.QueryRowContext(ctx, "SELECT id FROM accounts WHERE user_id = ?", profile.UserID).Scan(&existingID)
	created := false
	accountID := existingID
	if errors.Is(err, sql.ErrNoRows) {
		accountID = randomTokenID()
		var nextOrder int
		_ = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(sort_order), -1) + 1 FROM accounts").Scan(&nextOrder)
		if _, err := tx.ExecContext(ctx, `
INSERT INTO accounts(
 id, user_id, label, username, avatar_url, edition, host, client_id, plan,
 status, status_reason, cooldown_until, concurrency_limit, last_used_at,
 last_refreshed_at, last_error, source, created_at, updated_at, sort_order
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			accountID, profile.UserID, truncate(label, 120), profile.Username, profile.AvatarURL,
			edition, host, profile.ClientID, profile.Plan, StatusActive, "", nil,
			s.DefaultConcurrency(), nil, nil, "", source, now, now, nextOrder); err != nil {
			return nil, false, err
		}
		created = true
	} else if err != nil {
		return nil, false, err
	} else {
		sets := []string{"updated_at = ?", "last_error = ''"}
		args := []any{now}
		for _, pair := range [][2]string{
			{"username", profile.Username}, {"avatar_url", profile.AvatarURL},
			{"edition", profile.Edition}, {"host", profile.Host}, {"client_id", profile.ClientID},
			{"plan", profile.Plan}, {"source", profile.Source},
		} {
			if pair[1] != "" {
				sets = append(sets, pair[0]+" = ?")
				args = append(args, pair[1])
			}
		}
		if label != "" {
			sets = append(sets, "label = ?")
			args = append(args, truncate(label, 120))
		}
		var status string
		_ = tx.QueryRowContext(ctx, "SELECT status FROM accounts WHERE id = ?", accountID).Scan(&status)
		if status == StatusRelogin || status == StatusCooldown || status == StatusInvalid {
			sets = append(sets, "status = ?", "status_reason = ''", "cooldown_until = NULL", "last_error = ''")
			args = append(args, StatusActive)
		}
		args = append(args, accountID)
		if _, err := tx.ExecContext(ctx, "UPDATE accounts SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...); err != nil {
			return nil, false, err
		}
	}
	// 清掉刷新器留下的记录（导入新令牌后重新尝试原生接口）
	_, _ = tx.ExecContext(ctx, "DELETE FROM settings WHERE key LIKE 'refresh:%' AND substr(key, -?) = ?",
		len(":"+accountID), ":"+accountID)
	if err := writeSecretsTx(ctx, tx, s.codec, accountID, TokenBundle{
		Token: profile.Token, RefreshToken: profile.RefreshToken,
		TokenExpiresAt: profile.TokenExpiresAt, RefreshExpiresAt: profile.RefreshExpiresAt,
	}, now); err != nil {
		return nil, false, err
	}
	device := imported.Device
	if device.MachineID == "" && device.DeviceID == "" {
		def := config.DefaultTraeProfile()
		device = BuildDevice(def.LoginAppVersion, def.IDEVersion, def.IDEVersionCode, profile.UserID, "")
	}
	writeDevice := created || replaceDevice
	if !writeDevice {
		var existingDevice string
		if derr := tx.QueryRowContext(ctx, "SELECT account_id FROM account_devices WHERE account_id = ?", accountID).Scan(&existingDevice); errors.Is(derr, sql.ErrNoRows) {
			writeDevice = true
		} else if derr != nil {
			return nil, false, derr
		}
	}
	if writeDevice {
		if err := upsertDeviceTx(ctx, tx, accountID, device, now); err != nil {
			return nil, false, err
		}
		if device.PrivateKeyPEM != "" {
			enc, err := s.codec.Encrypt(device.PrivateKeyPEM)
			if err != nil {
				return nil, false, err
			}
			if _, err := tx.ExecContext(ctx, `
INSERT INTO account_device_keys(account_id, private_key_enc, created_at) VALUES(?,?,?)
ON CONFLICT(account_id) DO UPDATE SET private_key_enc=excluded.private_key_enc, created_at=excluded.created_at`,
				accountID, enc, now); err != nil {
				return nil, false, err
			}
			if err := writeCredentialTx(ctx, tx, accountID, storage.CredentialDevicePrivateKey, device.PrivateKeyPEM, enc, 0, now); err != nil {
				return nil, false, err
			}
		}
	}
	event := "account_reimported"
	if created {
		event = "account_imported"
	}
	if err := s.logEventTx(ctx, tx, &accountID, event, actor); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	rec, err := s.Get(ctx, accountID)
	return rec, created, err
}
