package account

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/devicespec"
)

// DeviceBucket 描述一个账号所属的“虚拟机器”（设备桶）：
// 桶内账号共用同一份设备画像、主机名与设备令牌；不同桶的画像与令牌互不相同。
// 桶的作用域与网络出口对齐：账号在号池里时以号池为桶，号池绑定的出口即这台机器的出口 IP。
type DeviceBucket struct {
	// Key 是桶的稳定标识；同一 Key 生成同一台虚拟机器。
	Key string
	// PoolID 是账号所属号池（可为空）；签发设备令牌时据此解析绑定的网络出口，
	// 让令牌与账号请求从同一出口签发。
	PoolID string
}

// DeviceBucketKey 组合设备桶键：账号在号池里时以号池为作用域，否则用默认作用域；
// shards > 1 时按账号哈希在作用域内再分片，避免一个出口/号池下所有账号共用一台机器。
func DeviceBucketKey(poolID, accountID string, shards int) string {
	poolID = strings.TrimSpace(poolID)
	accountID = strings.TrimSpace(accountID)
	scope := "default"
	if poolID != "" {
		scope = "pool:" + poolID
	}
	if shards <= 1 || accountID == "" {
		return scope
	}
	sum := sha256.Sum256([]byte("buddy-bucket-shard\x00" + scope + "\x00" + accountID))
	idx := binary.BigEndian.Uint32(sum[:4]) % uint32(shards)
	return fmt.Sprintf("%s#%d", scope, idx)
}

const bucketNameAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// bucketHostnameFor 按桶键确定性地生成主机名（与画像里的主机名、X-Device-Name 保持一致）。
func bucketHostnameFor(key string) string {
	sum := sha256.Sum256([]byte("buddy-device-hostname\x00" + key))
	rng := newDetRand(sum[:])
	var b strings.Builder
	b.WriteString(rng.pick([]string{"DESKTOP", "LAPTOP", "PC", "WIN"}))
	b.WriteByte('-')
	for i := 0; i < 7; i++ {
		b.WriteByte(bucketNameAlphabet[rng.intn(len(bucketNameAlphabet))])
	}
	return b.String()
}

// turingBucketProfile 是一台“虚拟机器”的设备画像：bin 用于 tmf 请求，json 用于令牌 C 段。
type turingBucketProfile struct {
	bin      []byte
	json     []byte
	hostname string
}

// buildBucketProfile 以真实 SDK 采集到的模板为基底，按桶键确定性地生成设备画像：
// 硬件取自 devicespec，机器标识、磁盘、MAC、主机名、安装软件列表等都由桶键派生，
// 同桶稳定、桶间互不关联；模板中的路径与进程列表也按桶改写。
type bucketApp struct {
	name      string
	publisher string
	exe       string
	version   string
}

var bucketApps = []bucketApp{
	{"WeChat", "Tencent Technology (Shenzhen) Company Limited", "WeChat.exe", "3.9.11.25"},
	{"QQ", "Tencent Technology (Shenzhen) Company Limited", "QQ.exe", "9.9.15"},
	{"Google Chrome", "Google LLC", "chrome.exe", "131.0.6778.205"},
	{"Microsoft Edge", "Microsoft Corporation", "msedge.exe", "131.0.2903.112"},
	{"Visual Studio Code", "Microsoft Corporation", "Code.exe", "1.96.2"},
	{"Git", "The Git Development Community", "git.exe", "2.47.1"},
	{"7-Zip", "Igor Pavlov", "7zFM.exe", "24.09"},
	{"Everything", "voidtools", "Everything.exe", "1.4.1.1026"},
	{"VLC media player", "VideoLAN", "vlc.exe", "3.0.21"},
	{"Node.js", "Node.js Foundation", "node.exe", "20.19.5"},
	{"Python 3.12", "Python Software Foundation", "python.exe", "3.12.8"},
	{"Wireshark", "The Wireshark developer community", "Wireshark.exe", "4.4.2"},
	{"Notepad++", "Notepad++ Team", "notepad++.exe", "8.7.7"},
	{"Docker Desktop", "Docker Inc.", "Docker Desktop.exe", "4.37.1"},
	{"Steam", "Valve Corporation", "steam.exe", "2.10.91.91"},
	{"Firefox", "Mozilla", "firefox.exe", "133.0.3"},
	{"OBS Studio", "OBS Project", "obs64.exe", "31.0.0"},
	{"Postman", "Postman", "Postman.exe", "11.22.0"},
	{"Bandizip", "Bandisoft", "Bandizip.exe", "7.39"},
	{"PotPlayer", "Kakao", "PotPlayerMini64.exe", "1.7.22398"},
}

var bucketFolderNames = []string{
	"$recycle.bin", "cache", "documents", "downloads", "drivers", "games", "logs",
	"music", "pictures", "program files", "program files (x86)", "programdata",
	"temp", "users", "videos", "windows", "workspace", "appdata", "backup", "tools",
}

var bucketAppDataNames = []string{
	"adobe", "android", "apple", "bandizip", "clash verge", "common files", "discord",
	"docker", "dotnet", "everything", "git", "go", "google", "intel", "jetbrains",
	"microsoft", "mozilla", "nodejs", "nvidia", "obs-studio", "ollama", "postman",
	"python", "qq", "steam", "tencent", "vmware", "vscode", "wechat", "wireshark",
	"zoom", "npm", "pip", "rust", "cargo", "gradle", "maven", "unity", "epic", "blender",
}

func buildBucketProfile(bucketKey string, nowMs int64) (*turingBucketProfile, error) {
	data, err := loadTuringNative()
	if err != nil {
		return nil, err
	}
	key := strings.TrimSpace(bucketKey)
	if key == "" {
		key = "install"
	}
	sum := sha256.Sum256([]byte("buddy-device-bucket\x00" + key))
	rng := newDetRand(sum[:])
	spec := devicespec.Specs[int(sum[0])%len(devicespec.Specs)]
	hostname := bucketHostnameFor(key)
	cpuVendor := bucketCPUVendor(spec)
	gpuEntry := bucketGPUEntry(rng, spec.GPU)
	gpuField := gpuEntry + ":" + gpuEntry + ":" + gpuEntry
	firstBoot := int64(1750000000) + int64(rng.intn(300*24*3600))
	ipList := bucketIPList(rng)
	cpuid := strings.ToUpper(rng.hex(8))
	machineGUID := strings.ToUpper(rng.uuid())
	serial := rng.alnumUpper(8)

	// bin 画像里需要按桶改写的字段（键是画像 map 的字段号）。
	overrides := map[int]string{
		3000: strconv.FormatInt(nowMs-1075, 10),
		3002: cpuid,
		3004: machineGUID,
		3006: machineGUID,
		3007: serial,
		3008: serial,
		3010: serial,
		3014: rng.alnumUpper(11),
		3015: spec.CPUBrand,
		3016: rng.digits(11),
		3018: bucketMACList(rng),
		3019: bucketDiskEntry(rng, spec),
		3020: strings.ToUpper(rng.hex(16)),
		// 3021 是上游校验的硬件签名，改动会被 tmf 拒绝（实测逐字段试探），保持模板原值。
		3022: cpuVendor,
		3023: spec.Manufacturer,
		3025: gpuField,
		3026: bucketMemoryModules(rng, spec),
		3027: rng.digits(12),
		3028: spec.OSRelease,
		3031: strconv.FormatInt(firstBoot+int64(rng.intn(30*24*3600)), 10),
		3032: strconv.FormatInt(firstBoot+int64(60*24*3600)+int64(rng.intn(60*24*3600)), 10),
		3033: rng.uuid(),
		3046: spec.Model,
		3070: bucketDirList(rng, firstBoot),
		3071: bucketAppDataList(rng, firstBoot),
		3072: bucketInstalledApps(rng, firstBoot),
		3073: bucketUninstallEntries(rng, firstBoot),
		3074: bucketSID(rng),
		3075: "{" + strings.ToUpper(rng.uuid()) + "}",
		3076: rng.digits(18),
		3077: bucketModuleList(rng),
		3084: hostname,
		3086: strconv.FormatInt(firstBoot, 10),
		3087: rng.digits(8),
		3089: ipList,
		3090: strings.ToUpper(rng.hex(34)),
		3091: strings.ToUpper(rng.hex(34)),
		3098: bucketProcessList(rng),
	}
	guidHex := strings.ToUpper(rng.hex(16))
	baseMs := (firstBoot + int64(rng.intn(100*24*3600))) * 1000
	t1 := baseMs + int64(rng.intn(1000))
	t2 := t1 + int64(rng.intn(10))
	overrides[3067] = fmt.Sprintf("%s;%d;%d;%d", guidHex, t1, t1, t1)
	overrides[3068] = fmt.Sprintf("%s;%d;%d;%d", guidHex, t1, t1, t2)

	sdkSerial := rng.alnumUpper(16)
	bin, err := patchProfileBin(data.profileBase, overrides, sdkSerial, nowMs)
	if err != nil {
		return nil, err
	}

	var js map[string]string
	if err := json.Unmarshal(data.profileJSONBase, &js); err != nil {
		return nil, err
	}
	js["1"] = hostname
	js["2"] = spec.Model
	js["5"] = spec.OSRelease
	js["8"] = strconv.FormatInt(firstBoot, 10)
	js["9"] = rng.digits(8)
	js["12"] = ipList
	js["15"] = fmt.Sprintf("%dx%d", spec.ScreenWidth, spec.ScreenHeight)
	js["16"] = strconv.FormatInt(nowMs, 10)
	js["17"] = cpuid
	js["18"] = spec.CPUBrand
	js["19"] = cpuVendor
	js["22"] = spec.Manufacturer
	js["23"] = gpuField

	var jb bytes.Buffer
	enc := json.NewEncoder(&jb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(js); err != nil {
		return nil, err
	}
	return &turingBucketProfile{
		bin:      bin,
		json:     bytes.TrimRight(jb.Bytes(), "\n"),
		hostname: hostname,
	}, nil
}

func bucketCPUVendor(spec devicespec.Spec) string {
	if strings.Contains(strings.ToLower(spec.CPUManufacturer), "amd") {
		return "AuthenticAMD"
	}
	return "GenuineIntel"
}

func bucketGPUEntry(rng *detRand, gpu string) string {
	vendor := "10DE"
	upper := strings.ToUpper(gpu)
	switch {
	case strings.Contains(upper, "AMD"), strings.Contains(upper, "RADEON"):
		vendor = "1002"
	case strings.Contains(upper, "INTEL"), strings.Contains(upper, "IRIS"), strings.Contains(upper, "UHD"):
		vendor = "8086"
	}
	return fmt.Sprintf("%s-%s-%s-%s-%s-%s", gpu, vendor,
		strings.ToUpper(rng.hex(2)), strings.ToUpper(rng.hex(4)),
		strings.ToUpper(rng.hex(1)), rng.digits(10))
}

func bucketIPList(rng *detRand) string {
	ips := []string{
		fmt.Sprintf("192.168.%d.%d", 1+rng.intn(254), 2+rng.intn(253)),
		fmt.Sprintf("169.254.%d.%d", 1+rng.intn(254), 1+rng.intn(254)),
		fmt.Sprintf("10.%d.%d.%d", rng.intn(255), rng.intn(255), 2+rng.intn(253)),
	}
	if rng.intn(2) == 0 {
		ips = append(ips, fmt.Sprintf("172.%d.%d.1", 16+rng.intn(16), rng.intn(254)))
	}
	return strings.Join(ips, ",")
}

func bucketMACList(rng *detRand) string {
	parts := make([]string, 0, 9)
	for i := 0; i < 6; i++ {
		parts = append(parts, strings.ToUpper(rng.hex(2)))
	}
	parts = append(parts, "0000", "0001")
	return strings.Join(parts, "_") + "."
}

func bucketDiskEntry(rng *detRand, spec devicespec.Spec) string {
	var b strings.Builder
	for _, c := range strings.ToUpper(spec.Disk) {
		if (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
		} else {
			b.WriteByte('_')
		}
	}
	prod := b.String()
	if len(prod) > 20 {
		prod = prod[:20]
	}
	return fmt.Sprintf("DISK&VEN_NVME&PROD_%s\\5&%s&0&000000", prod, strings.ToUpper(rng.hex(4)))
}

func bucketMemoryModules(rng *detRand, spec devicespec.Spec) string {
	vendors := []string{"Samsung", "SK Hynix", "Micron"}
	count, moduleGB := 2, spec.MemoryGB/2
	if spec.MemoryGB < 8 || spec.MemoryGB%2 != 0 {
		count, moduleGB = 1, spec.MemoryGB
	}
	if moduleGB <= 0 {
		moduleGB = 8
	}
	bytes := int64(moduleGB) * 1024 * 1024 * 1024
	parts := make([]string, 0, count)
	for i := 0; i < count; i++ {
		part := fmt.Sprintf("M%d%s%s  ", 4+rng.intn(6), strings.ToUpper(rng.alnumUpper(7)), strings.ToUpper(rng.hex(2)))
		parts = append(parts, fmt.Sprintf("%s:%s:%s:%d", rng.pick(vendors), strings.ToUpper(rng.hex(4)), part, bytes))
	}
	return strings.Join(parts, ";")
}

func bucketDirList(rng *detRand, firstBoot int64) string {
	names := append([]string(nil), bucketFolderNames...)
	rng.shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	n := 12 + rng.intn(8)
	if n > len(names) {
		n = len(names)
	}
	names = names[:n]
	sort.Strings(names)
	entries := make([]string, 0, n)
	for _, name := range names {
		ms := (firstBoot + int64(rng.intn(120*24*3600))) * 1000
		entries = append(entries, fmt.Sprintf("%s:%d", name, ms))
	}
	return strings.Join(entries, "?")
}

func bucketAppDataList(rng *detRand, firstBoot int64) string {
	names := append([]string(nil), bucketAppDataNames...)
	rng.shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	n := 20 + rng.intn(15)
	if n > len(names) {
		n = len(names)
	}
	names = names[:n]
	sort.Strings(names)
	entries := make([]string, 0, n)
	for _, name := range names {
		ms := (firstBoot + int64(rng.intn(180*24*3600))) * 1000
		entries = append(entries, fmt.Sprintf("%s:%d", name, ms))
	}
	return strings.Join(entries, "?")
}

func bucketInstalledApps(rng *detRand, firstBoot int64) string {
	apps := append([]bucketApp(nil), bucketApps...)
	rng.shuffle(len(apps), func(i, j int) { apps[i], apps[j] = apps[j], apps[i] })
	n := 6 + rng.intn(8)
	if n > len(apps) {
		n = len(apps)
	}
	entries := make([]string, 0, n)
	for _, app := range apps[:n] {
		path := "C%3A\\Program Files\\" + app.name + "\\" + app.exe
		if rng.intn(2) == 0 {
			path = "C%3A\\Program Files (x86)\\" + app.name + "\\" + app.exe
		}
		ms := (firstBoot + int64(rng.intn(180*24*3600))) * 1000
		size := 20000 + rng.intn(900000)
		entries = append(entries, fmt.Sprintf("%s?%s,0?%s?%s?%d?%d?%s",
			rng.uuid(), path, app.name, app.publisher, ms, size, app.version))
	}
	return strings.Join(entries, "&")
}

func bucketUninstallEntries(rng *detRand, firstBoot int64) string {
	apps := append([]bucketApp(nil), bucketApps...)
	rng.shuffle(len(apps), func(i, j int) { apps[i], apps[j] = apps[j], apps[i] })
	n := 6 + rng.intn(6)
	if n > len(apps) {
		n = len(apps)
	}
	entries := make([]string, 0, n)
	for _, app := range apps[:n] {
		key := strings.ToUpper(rng.hex(20))
		if rng.intn(2) == 0 {
			key = "{" + strings.ToUpper(rng.uuid()) + "}_is1"
		}
		path := "C%3A\\Program Files\\" + app.name + "\\" + app.exe
		if rng.intn(2) == 0 {
			path = "C%3A\\Program Files (x86)\\" + app.name + "\\" + app.exe
		}
		day := (firstBoot + int64(rng.intn(180*24*3600))) / 86400
		entries = append(entries, fmt.Sprintf("%s?%s,0?%s?%s?%d?%d?%s",
			key, path, app.name, app.publisher, day, 20000+rng.intn(900000), app.version))
	}
	return strings.Join(entries, "&")
}

func bucketSID(rng *detRand) string {
	return fmt.Sprintf("S-1-5-21-%d-%d-%d-1001",
		1000000000+rng.intn(900000000), 100000000+rng.intn(900000000), 100000000+rng.intn(900000000))
}

func bucketModuleList(rng *detRand) string {
	modules := []string{
		"c%3a\\windows\\system32\\ntdll.dll",
		"c%3a\\windows\\system32\\kernel32.dll",
		"c%3a\\windows\\system32\\user32.dll",
		"c%3a\\windows\\system32\\shell32.dll",
		"c%3a\\windows\\system32\\advapi32.dll",
		"c%3a\\windows\\system32\\wininet.dll",
	}
	n := 4 + rng.intn(3)
	if n > len(modules) {
		n = len(modules)
	}
	entries := make([]string, 0, n)
	for _, mod := range modules[:n] {
		hash := ""
		if rng.intn(2) == 0 {
			hash = strings.ToUpper(rng.hex(16))
		}
		entries = append(entries, fmt.Sprintf("%s:::%s;", mod, hash))
	}
	return strings.Join(entries, "")
}

func bucketProcessList(rng *detRand) string {
	app := bucketApps[rng.intn(len(bucketApps))]
	pid := 1000 + rng.intn(50000)
	return fmt.Sprintf("%d \"C:\\Program Files\\%s\\%s\" --background", pid, app.name, app.exe)
}

// ---------- 确定性随机源 ----------

type detRand struct {
	seed [32]byte
	ctr  uint64
}

func newDetRand(seed []byte) *detRand {
	var d detRand
	copy(d.seed[:], seed)
	return &d
}

func (d *detRand) bytes(n int) []byte {
	out := make([]byte, 0, n)
	for len(out) < n {
		var block [40]byte
		copy(block[:32], d.seed[:])
		binary.BigEndian.PutUint64(block[32:], d.ctr)
		d.ctr++
		sum := sha256.Sum256(block[:])
		out = append(out, sum[:]...)
	}
	return out[:n]
}

func (d *detRand) u32() uint32 { return binary.BigEndian.Uint32(d.bytes(4)) }

func (d *detRand) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(d.u32() % uint32(n))
}

func (d *detRand) pick(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return list[d.intn(len(list))]
}

func (d *detRand) hex(n int) string { return hex.EncodeToString(d.bytes(n)) }

func (d *detRand) alnumUpper(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = bucketNameAlphabet[d.intn(len(bucketNameAlphabet))]
	}
	return string(b)
}

func (d *detRand) digits(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('0' + d.intn(10))
	}
	return string(b)
}

func (d *detRand) uuid() string {
	raw := d.bytes(16)
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return formatUUID(raw)
}

func (d *detRand) shuffle(n int, swap func(i, j int)) {
	for i := n - 1; i > 0; i-- {
		j := d.intn(i + 1)
		swap(i, j)
	}
}

// ---------- 画像模板改写 ----------

// patchProfileBin 把模板里内层 SimpleList 的数据换成按桶改写后的数据，
// 并同步修正 SimpleList 的长度字段，其余外层字段原样保留。
func patchProfileBin(template []byte, overrides map[int]string, sdkSerial string, nowMs int64) ([]byte, error) {
	r := &tarsReader{b: template}
	var lenStart, dataStart, dataEnd int
	found := false
	for r.i < len(template) && !found {
		ty, tag, err := r.head()
		if err != nil {
			return nil, err
		}
		switch {
		case ty == tarsTypeStructBegin:
			if err := r.skip(tarsTypeStructBegin); err != nil {
				return nil, err
			}
		case ty == tarsTypeList && tag == 3:
			n, err := r.readInt()
			if err != nil || n != 1 {
				return nil, errors.New("设备画像模板缺少列表项")
			}
			ety, _, err := r.head()
			if err != nil || ety != tarsTypeStructBegin {
				return nil, errors.New("设备画像模板列表项不是结构体")
			}
			for {
				fty, ftag, ferr := r.head()
				if ferr != nil {
					return nil, ferr
				}
				if fty == tarsTypeStructEnd {
					break
				}
				if fty == tarsTypeSimpleList && ftag == 3 {
					if _, _, serr := r.head(); serr != nil { // 元素类型
						return nil, serr
					}
					lenStart = r.i
					l, lerr := r.readInt()
					if lerr != nil || r.i+l > len(template) {
						return nil, io.ErrUnexpectedEOF
					}
					dataStart, dataEnd = r.i, r.i+l
					found = true
					break
				}
				if serr := r.skip(fty); serr != nil {
					return nil, serr
				}
			}
		default:
			if err := r.skip(ty); err != nil {
				return nil, err
			}
		}
	}
	if !found {
		return nil, errors.New("设备画像模板缺少 SimpleList")
	}
	inner, err := rewriteProfileInner(template[dataStart:dataEnd], overrides, sdkSerial, nowMs)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(template)+len(inner)-len(template[dataStart:dataEnd])+4)
	out = append(out, template[:lenStart]...)
	out = append(out, tarsInt(len(inner), 0)...)
	out = append(out, inner...)
	out = append(out, template[dataEnd:]...)
	return out, nil
}

// rewriteProfileInner 按字段改写画像内层数据：tag0 为采集时间戳，tag1 为 SDK 实例信息，
// tag2 为设备字段 map（按 overrides 替换），其余字段原样复制。
func rewriteProfileInner(inner []byte, overrides map[int]string, sdkSerial string, nowMs int64) ([]byte, error) {
	r := &tarsReader{b: inner}
	out := make([]byte, 0, len(inner))
	for r.i < len(inner) {
		fieldStart := r.i
		ty, tag, err := r.head()
		if err != nil {
			return nil, err
		}
		switch {
		case ty == tarsTypeLong && tag == 0:
			if r.i+8 > len(inner) {
				return nil, io.ErrUnexpectedEOF
			}
			r.i += 8
			out = append(out, tarsHead(tarsTypeLong, 0)...)
			var buf [8]byte
			binary.BigEndian.PutUint64(buf[:], uint64(nowMs))
			out = append(out, buf[:]...)
		case ty == tarsTypeStructBegin && tag == 1:
			part, perr := rewriteInstanceStruct(r, inner, sdkSerial)
			if perr != nil {
				return nil, perr
			}
			out = append(out, part...)
		case ty == tarsTypeMap && tag == 2:
			part, perr := rewriteFieldMap(r, inner, overrides)
			if perr != nil {
				return nil, perr
			}
			out = append(out, part...)
		default:
			if serr := r.skip(ty); serr != nil {
				return nil, serr
			}
			out = append(out, inner[fieldStart:r.i]...)
		}
	}
	return out, nil
}

func rewriteInstanceStruct(r *tarsReader, inner []byte, sdkSerial string) ([]byte, error) {
	out := append([]byte(nil), tarsHead(tarsTypeStructBegin, 1)...)
	for {
		fs := r.i
		ty, tag, err := r.head()
		if err != nil {
			return nil, err
		}
		if ty == tarsTypeStructEnd {
			out = append(out, tarsHead(tarsTypeStructEnd, 0)...)
			return out, nil
		}
		if ty == tarsTypeString1 && tag == 2 {
			n, nerr := r.u8()
			if nerr != nil || r.i+int(n) > len(inner) {
				return nil, io.ErrUnexpectedEOF
			}
			r.i += int(n)
			out = append(out, tarsString(sdkSerial, 2)...)
			continue
		}
		if serr := r.skip(ty); serr != nil {
			return nil, serr
		}
		out = append(out, inner[fs:r.i]...)
	}
}

func rewriteFieldMap(r *tarsReader, inner []byte, overrides map[int]string) ([]byte, error) {
	out := append([]byte(nil), tarsHead(tarsTypeMap, 2)...)
	n, err := r.readInt()
	if err != nil {
		return nil, err
	}
	out = append(out, tarsInt(n, 0)...)
	for j := 0; j < n; j++ {
		ks := r.i
		kty, _, kerr := r.head()
		if kerr != nil {
			return nil, kerr
		}
		key := 0
		switch kty {
		case tarsTypeZero:
		case tarsTypeByte:
			v, verr := r.u8()
			if verr != nil {
				return nil, verr
			}
			key = int(v)
		case tarsTypeShort:
			if r.i+2 > len(inner) {
				return nil, io.ErrUnexpectedEOF
			}
			key = int(binary.BigEndian.Uint16(inner[r.i:]))
			r.i += 2
		case tarsTypeInt:
			v, verr := r.readU32()
			if verr != nil {
				return nil, verr
			}
			key = v
		default:
			return nil, fmt.Errorf("设备画像字段键类型不支持：%d", kty)
		}
		out = append(out, inner[ks:r.i]...)

		vs := r.i
		vty, vtag, verr := r.head()
		if verr != nil {
			return nil, verr
		}
		if err := r.skip(vty); err != nil {
			return nil, err
		}
		if v, ok := overrides[key]; ok {
			out = append(out, tarsString(v, vtag)...)
		} else {
			out = append(out, inner[vs:r.i]...)
		}
	}
	return out, nil
}
