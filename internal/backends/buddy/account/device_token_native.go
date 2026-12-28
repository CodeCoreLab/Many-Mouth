package account

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/many-mouth/many-mouth/internal/core/egress"
)

// 纯 Go 实现的 Turing 设备令牌签发（不依赖 Wine / Node / 官方客户端）。
//
// 流程与官方 turing-sdk（TuringShieldSDK.dll）一致：
//  1. 生成 12 位随机 seed，向 https://tdid.m.qq.com/tmf 发 Tars 请求：
//     field1 = RSA-PKCS1v15(seed)（公钥取自 DLL 内嵌 PEM），
//     field2 = XXTEA(seed||0000, pad4(zlib(设备画像)) + LE32(len))。
//  2. 解析 Tars 响应：field2 用同一 seed 做 XXTEA 解密 + zlib，
//     得到 v2 票据（"v2:..."）与 32 位十六进制 id。
//  3. 组装 v3 令牌：
//     A = 0x00 || nonce(8B 大端毫秒时间) || XXTEA(MD5("HtIs!oM*4d4zcDf^"||nonce)[:16],
//     pad4(zlib(d2)) + LE32(len))，d2 是带票据的 Tars 结构；
//     C = IV(16B) || AES-256-CBC(SHA256(id), PKCS7(zlib(设备画像 JSON)))；
//     token = "v3:" + base64(A) + "#0#" + base64(C)。
//
// 设备画像以一次真实 SDK 采集的模板为基底，按设备桶（DeviceBucket）确定性地生成虚拟机器：
// 同桶共用一份画像与令牌，不同桶的画像与令牌互不相同。

//go:embed turingdata/profile.bin turingdata/profile.json turingdata/d2_head.bin turingdata/d2_mid.bin turingdata/pubkey.txt
var turingNativeFS embed.FS

const (
	turingTMUEndpoint = "https://tdid.m.qq.com/tmf"
	turingMarker      = "03099226090418010700490635632937"
	turingXXTEAKey16  = "HtIs!oM*4d4zcDf^"
	turingSeedLen     = 12
	turingTailLen     = 32
	turingTokenPrefix = "v3:"
	turingTokenSep    = "#0#"
	turingResponseCap = 1 << 20
)

// Tars 编码类型（与 tars2go 的 codec 常量一致）。
const (
	tarsTypeByte        byte = 0
	tarsTypeShort       byte = 1
	tarsTypeInt         byte = 2
	tarsTypeLong        byte = 3
	tarsTypeString1     byte = 6
	tarsTypeString4     byte = 7
	tarsTypeMap         byte = 8
	tarsTypeList        byte = 9
	tarsTypeStructBegin byte = 10
	tarsTypeStructEnd   byte = 11
	tarsTypeZero        byte = 12
	tarsTypeSimpleList  byte = 13
)

type turingNativeTemplates struct {
	profileBase     []byte // 设备画像 Tars 基底（14096 字节，按桶改写后使用）
	profileJSONBase []byte // C 段设备画像 JSON 基底（644 字节，按桶改写后使用）
	d2Head          []byte // d2 模板：0x09 到 nonce 之前
	d2Mid           []byte // d2 模板：票据之后到 tag7 随机串之前
	pub             *rsa.PublicKey
}

var (
	turingNativeOnce sync.Once
	turingNative     *turingNativeTemplates
	turingNativeErr  error
)

var turingNativeHTTPClient = &http.Client{Timeout: turingFetchTimeout}

func loadTuringNative() (*turingNativeTemplates, error) {
	turingNativeOnce.Do(func() {
		read := func(name string) ([]byte, error) {
			return turingNativeFS.ReadFile("turingdata/" + name)
		}
		profile, err := read("profile.bin")
		if err != nil {
			turingNativeErr = err
			return
		}
		profileJSON, err := read("profile.json")
		if err != nil {
			turingNativeErr = err
			return
		}
		d2Head, err := read("d2_head.bin")
		if err != nil {
			turingNativeErr = err
			return
		}
		d2Mid, err := read("d2_mid.bin")
		if err != nil {
			turingNativeErr = err
			return
		}
		pemBytes, err := read("pubkey.txt")
		if err != nil {
			turingNativeErr = err
			return
		}
		block, _ := pem.Decode(pemBytes)
		if block == nil {
			turingNativeErr = errors.New("turing 公钥 PEM 解析失败")
			return
		}
		pubAny, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			turingNativeErr = err
			return
		}
		pub, ok := pubAny.(*rsa.PublicKey)
		if !ok {
			turingNativeErr = errors.New("turing 公钥不是 RSA")
			return
		}
		turingNative = &turingNativeTemplates{
			profileBase:     profile,
			profileJSONBase: profileJSON,
			d2Head:          d2Head,
			d2Mid:           d2Mid,
			pub:             pub,
		}
	})
	return turingNative, turingNativeErr
}

// fetchNativeTuringToken 走纯 Go 链路为指定设备桶取一次设备令牌；
// 账号所在号池绑定了网络出口时，签发请求也经同一出口发出。
func fetchNativeTuringToken(ctx context.Context, bucket DeviceBucket) (string, *turingFetchError) {
	seed, err := randomAlnum(turingSeedLen)
	if err != nil {
		return "", &turingFetchError{message: "生成随机种子失败：" + sanitizeWorkerMessage(err.Error())}
	}
	nowMs := time.Now().UnixMilli()
	profile, err := buildBucketProfile(bucket.Key, nowMs)
	if err != nil {
		return "", &turingFetchError{message: "生成设备画像失败：" + sanitizeWorkerMessage(err.Error())}
	}
	body, err := buildTuringRequest(string(seed), profile.bin)
	if err != nil {
		return "", &turingFetchError{message: "构造 tmf 请求失败：" + sanitizeWorkerMessage(err.Error())}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, turingTMUEndpoint, bytes.NewReader(body))
	if err != nil {
		return "", &turingFetchError{message: "构造 tmf 请求失败：" + sanitizeWorkerMessage(err.Error())}
	}
	req.Close = true
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", "TMFShark/1.0")
	client, cleanup, cerr := turingHTTPClientForBucket(bucket)
	if cerr != nil {
		return "", &turingFetchError{message: cerr.Error()}
	}
	defer cleanup()
	resp, err := client.Do(req)
	if err != nil {
		return "", &turingFetchError{message: "tmf 请求失败：" + sanitizeWorkerMessage(err.Error())}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, turingResponseCap))
	if err != nil {
		return "", &turingFetchError{message: "读取 tmf 响应失败：" + sanitizeWorkerMessage(err.Error())}
	}
	if resp.StatusCode != http.StatusOK {
		return "", &turingFetchError{message: fmt.Sprintf("tmf 响应 HTTP %d", resp.StatusCode)}
	}
	ticket, idHex, err := parseTuringResponse(raw, string(seed))
	if err != nil {
		return "", &turingFetchError{message: "解析 tmf 响应失败：" + sanitizeWorkerMessage(err.Error())}
	}
	tok, err := buildNativeTuringToken(ticket, idHex, profile.json)
	if err != nil {
		return "", &turingFetchError{message: "组装设备令牌失败：" + sanitizeWorkerMessage(err.Error())}
	}
	if !isPlausibleDeviceToken(tok) {
		return "", &turingFetchError{message: "组装出的设备令牌形态异常"}
	}
	return tok, nil
}

// turingHTTPClientForBucket 返回签发令牌用的 HTTP 客户端：
// 桶所属号池（或 buddy 后端）绑定了网络出口时经该出口访问 tmf；绑定的出口不可用时直接报错，
// 不回退直连（与账号请求的出口语义一致）；未绑定任何出口时走直连客户端。
func turingHTTPClientForBucket(bucket DeviceBucket) (*http.Client, func(), error) {
	profile, matched, err := egress.Default().Resolve(ProviderID, strings.TrimSpace(bucket.PoolID))
	if err != nil {
		return nil, nil, fmt.Errorf("网络出口不可用：%v", err)
	}
	if matched {
		client, cerr := egress.NewClientForProfile(profile, turingFetchTimeout)
		if cerr != nil {
			return nil, nil, fmt.Errorf("网络出口不可用：%v", cerr)
		}
		return client, func() {
			if tr, ok := client.Transport.(*http.Transport); ok {
				tr.CloseIdleConnections()
			}
		}, nil
	}
	return turingNativeHTTPClient, func() {}, nil
}

// buildTuringRequest 构造 tmf 请求体：外层是 Tars 字段序列（tag0 结构、tag1/tag2 两个 SimpleList）。
func buildTuringRequest(seed string, profile []byte) ([]byte, error) {
	data, err := loadTuringNative()
	if err != nil {
		return nil, err
	}
	zc, err := zlibCompress(profile, zlib.BestCompression)
	if err != nil {
		return nil, err
	}
	f2 := xxteaSeal(zc, append([]byte(seed), 0, 0, 0, 0))
	rsaCipher, err := rsa.EncryptPKCS1v15(rand.Reader, data.pub, []byte(seed))
	if err != nil {
		return nil, err
	}
	f1 := make([]byte, 0, len(rsaCipher)+32)
	f1 = append(f1, tarsByte(1, 0)...)
	f1 = append(f1, tarsSimpleList(rsaCipher, 1)...)
	f1 = append(f1, tarsString("EP_TuringMM", 2)...)
	f1 = append(f1, tarsHead(tarsTypeZero, 3)...)

	inner := make([]byte, 0, 64)
	inner = append(inner, tarsHead(tarsTypeStructBegin, 0)...)
	inner = append(inner, tarsByte(20, 0)...)
	inner = append(inner, tarsString("", 1)...)
	inner = append(inner, tarsHead(tarsTypeZero, 2)...)
	inner = append(inner, tarsString(turingMarker, 3)...)
	inner = append(inner, tarsByte(1, 4)...)
	inner = append(inner, tarsHead(tarsTypeZero, 5)...)
	inner = append(inner, tarsHead(tarsTypeZero, 6)...)
	inner = append(inner, tarsHead(tarsTypeStructEnd, 0)...)

	body := make([]byte, 0, len(inner)+len(f1)+len(f2)+16)
	body = append(body, inner...)
	body = append(body, tarsSimpleList(f1, 1)...)
	body = append(body, tarsSimpleList(f2, 2)...)
	return body, nil
}

// parseTuringResponse 从 tmf 响应里取出 v2 票据与 32 位十六进制 id。
func parseTuringResponse(resp []byte, seed string) (ticket, idHex string, err error) {
	r := &tarsReader{b: resp}
	var f2 []byte
	for r.i < len(resp) {
		ty, tag, herr := r.head()
		if herr != nil {
			return "", "", herr
		}
		switch ty {
		case tarsTypeSimpleList:
			data, derr := r.readSimpleList()
			if derr != nil {
				return "", "", derr
			}
			if tag == 2 {
				f2 = data
			}
		case tarsTypeStructBegin:
			if serr := r.skip(tarsTypeStructBegin); serr != nil {
				return "", "", serr
			}
		default:
			if serr := r.skip(ty); serr != nil {
				return "", "", serr
			}
		}
	}
	if len(f2) == 0 {
		return "", "", errors.New("响应缺少 field2")
	}
	plain, err := xxteaOpen(f2, append([]byte(seed), 0, 0, 0, 0))
	if err != nil {
		return "", "", err
	}
	decoded, err := zlibDecompress(plain)
	if err != nil {
		return "", "", err
	}
	return parseTuringTicketBlock(decoded)
}

// parseTuringTicketBlock 解析响应明文里 SimpleList 的票据结构：
// tag1 STRING4 = v2 票据，tag5 STRING1 = 32 位 hex id，tag6 LONG 为结束标记。
func parseTuringTicketBlock(buf []byte) (ticket, idHex string, err error) {
	j := bytes.Index(buf, []byte("v2:"))
	if j < 6 {
		return "", "", errors.New("响应明文里没有 v2 票据")
	}
	r := &tarsReader{b: buf, i: j - 6}
	for r.i < len(buf) {
		ty, tag, herr := r.head()
		if herr != nil {
			break
		}
		switch ty {
		case tarsTypeString4:
			n, lerr := r.readU32()
			if lerr != nil || r.i+n > len(buf) {
				return "", "", errors.New("票据长度越界")
			}
			v := buf[r.i : r.i+n]
			r.i += n
			if tag == 1 {
				ticket = string(v)
			}
		case tarsTypeString1:
			n, lerr := r.u8()
			if lerr != nil || r.i+int(n) > len(buf) {
				return "", "", errors.New("字段长度越界")
			}
			v := buf[r.i : r.i+int(n)]
			r.i += int(n)
			if tag == 5 {
				idHex = string(v)
			}
		case tarsTypeLong:
			r.i += 8
			if tag == 6 {
				goto done
			}
		default:
			if serr := r.skip(ty); serr != nil {
				return "", "", serr
			}
		}
	}
done:
	if !strings.HasPrefix(ticket, "v2:") || len(ticket) < 16 {
		return "", "", errors.New("未解析到 v2 票据")
	}
	if len(idHex) != 32 {
		return "", "", errors.New("未解析到 32 位设备 id")
	}
	return ticket, idHex, nil
}

// buildNativeTuringToken 用票据、id 与桶设备画像 JSON 组装 v3 设备令牌。
func buildNativeTuringToken(ticket, idHex string, profileJSON []byte) (string, error) {
	data, err := loadTuringNative()
	if err != nil {
		return "", err
	}
	nowMs := time.Now().UnixMilli()
	nonce := make([]byte, 8)
	binary.BigEndian.PutUint64(nonce, uint64(nowMs))
	tail, err := randomAlnum(turingTailLen)
	if err != nil {
		return "", err
	}

	d2 := make([]byte, 0, len(data.d2Head)+8+2+5+len(ticket)+len(data.d2Mid)+3+2+turingTailLen)
	d2 = append(d2, data.d2Head...)
	d2 = append(d2, nonce...)
	d2 = append(d2, 0x20, 0x01) // tag2 BYTE 1
	d2 = append(d2, tarsString(ticket, 3)...)
	d2 = append(d2, data.d2Mid...)
	d2 = append(d2, 0x5c, 0x66, 0x00) // tag5 ZERO + tag6 空串
	d2 = append(d2, 0x76, byte(turingTailLen))
	d2 = append(d2, tail...)
	d2z, err := zlibCompress(d2, zlib.BestCompression)
	if err != nil {
		return "", err
	}
	keySum := md5.Sum(append([]byte(turingXXTEAKey16), nonce...))
	enc := xxteaSeal(d2z, keySum[:16])
	aSeg := make([]byte, 0, 1+8+len(enc))
	aSeg = append(aSeg, 0x00)
	aSeg = append(aSeg, nonce...)
	aSeg = append(aSeg, enc...)

	zj, err := zlibCompress(profileJSON, zlib.BestCompression)
	if err != nil {
		return "", err
	}
	padLen := aes.BlockSize - len(zj)%aes.BlockSize
	padded := make([]byte, 0, len(zj)+padLen)
	padded = append(padded, zj...)
	for i := 0; i < padLen; i++ {
		padded = append(padded, byte(padLen))
	}
	cKey := sha256.Sum256([]byte(idHex))
	block, err := aes.NewCipher(cKey[:])
	if err != nil {
		return "", err
	}
	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	cipherText := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(cipherText, padded)
	cSeg := make([]byte, 0, aes.BlockSize+len(cipherText))
	cSeg = append(cSeg, iv...)
	cSeg = append(cSeg, cipherText...)

	return turingTokenPrefix + base64.StdEncoding.EncodeToString(aSeg) + turingTokenSep +
		base64.StdEncoding.EncodeToString(cSeg), nil
}

// randomAlnum 生成 n 位随机字母数字串（与 SDK 的 seed / 尾串形态一致）。
func randomAlnum(n int) ([]byte, error) {
	const charset = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	out := make([]byte, n)
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	for i := 0; i < n; i++ {
		out[i] = charset[int(buf[i])%len(charset)]
	}
	return out, nil
}

// ---------- Tars 读写 ----------

func tarsHead(ty, tag byte) []byte {
	if tag < 15 {
		return []byte{(tag << 4) | ty}
	}
	return []byte{0xF0 | ty, tag}
}

func tarsByte(v, tag byte) []byte {
	if v == 0 {
		return tarsHead(tarsTypeZero, tag)
	}
	return append(tarsHead(tarsTypeByte, tag), v)
}

func tarsInt(v int, tag byte) []byte {
	if v >= -128 && v <= 127 {
		return tarsByte(byte(v), tag)
	}
	if v >= -32768 && v <= 32767 {
		return append(tarsHead(tarsTypeShort, tag), byte(v>>8), byte(v))
	}
	out := tarsHead(tarsTypeInt, tag)
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], uint32(int32(v)))
	return append(out, buf[:]...)
}

func tarsString(s string, tag byte) []byte {
	if len(s) > 255 {
		out := tarsHead(tarsTypeString4, tag)
		var buf [4]byte
		binary.BigEndian.PutUint32(buf[:], uint32(len(s)))
		out = append(out, buf[:]...)
		return append(out, s...)
	}
	return append(append(tarsHead(tarsTypeString1, tag), byte(len(s))), s...)
}

func tarsSimpleList(data []byte, tag byte) []byte {
	out := tarsHead(tarsTypeSimpleList, tag)
	out = append(out, tarsHead(tarsTypeByte, 0)...)
	out = append(out, tarsInt(len(data), 0)...)
	return append(out, data...)
}

type tarsReader struct {
	b []byte
	i int
}

func (r *tarsReader) u8() (byte, error) {
	if r.i >= len(r.b) {
		return 0, io.ErrUnexpectedEOF
	}
	v := r.b[r.i]
	r.i++
	return v, nil
}

func (r *tarsReader) readU32() (int, error) {
	if r.i+4 > len(r.b) {
		return 0, io.ErrUnexpectedEOF
	}
	v := int(binary.BigEndian.Uint32(r.b[r.i:]))
	r.i += 4
	return v, nil
}

func (r *tarsReader) head() (ty, tag byte, err error) {
	x, err := r.u8()
	if err != nil {
		return 0, 0, err
	}
	ty = x & 0x0f
	tag = x >> 4
	if tag == 15 {
		tag, err = r.u8()
		if err != nil {
			return 0, 0, err
		}
	}
	return ty, tag, nil
}

// readInt 读一个带 tag 头的整数（BYTE / SHORT / INT / ZERO）。
func (r *tarsReader) readInt() (int, error) {
	ty, _, err := r.head()
	if err != nil {
		return 0, err
	}
	switch ty {
	case tarsTypeZero:
		return 0, nil
	case tarsTypeByte:
		v, err := r.u8()
		return int(v), err
	case tarsTypeShort:
		if r.i+2 > len(r.b) {
			return 0, io.ErrUnexpectedEOF
		}
		v := int(binary.BigEndian.Uint16(r.b[r.i:]))
		r.i += 2
		return v, nil
	case tarsTypeInt:
		return r.readU32()
	}
	return 0, fmt.Errorf("tars: 整数类型不匹配（type=%d）", ty)
}

func (r *tarsReader) readSimpleList() ([]byte, error) {
	if _, _, err := r.head(); err != nil { // 元素类型
		return nil, err
	}
	n, err := r.readInt()
	if err != nil {
		return nil, err
	}
	if n < 0 || r.i+n > len(r.b) {
		return nil, io.ErrUnexpectedEOF
	}
	data := r.b[r.i : r.i+n]
	r.i += n
	return data, nil
}

func (r *tarsReader) skip(ty byte) error {
	switch ty {
	case tarsTypeByte:
		r.i++
	case tarsTypeShort:
		r.i += 2
	case tarsTypeInt:
		r.i += 4
	case tarsTypeLong:
		r.i += 8
	case tarsTypeString1:
		n, err := r.u8()
		if err != nil {
			return err
		}
		r.i += int(n)
	case tarsTypeString4:
		n, err := r.readU32()
		if err != nil {
			return err
		}
		r.i += n
	case tarsTypeZero:
	case tarsTypeStructBegin:
		for {
			t2, _, err := r.head()
			if err != nil {
				return err
			}
			if t2 == tarsTypeStructEnd {
				break
			}
			if err := r.skip(t2); err != nil {
				return err
			}
		}
	case tarsTypeSimpleList:
		if _, _, err := r.head(); err != nil {
			return err
		}
		n, err := r.readInt()
		if err != nil {
			return err
		}
		r.i += n
	case tarsTypeList:
		n, err := r.readInt()
		if err != nil {
			return err
		}
		for j := 0; j < n; j++ {
			t2, _, err := r.head()
			if err != nil {
				return err
			}
			if err := r.skip(t2); err != nil {
				return err
			}
		}
	case tarsTypeMap:
		n, err := r.readInt()
		if err != nil {
			return err
		}
		for j := 0; j < n*2; j++ {
			t2, _, err := r.head()
			if err != nil {
				return err
			}
			if err := r.skip(t2); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("tars: 不支持的类型 %d", ty)
	}
	if r.i > len(r.b) {
		return io.ErrUnexpectedEOF
	}
	return nil
}

// ---------- 加解密 / 压缩 ----------

// xxteaSeal 把明文按 pad4 + LE32(len) 封装后做 XXTEA 加密（Turing 请求与令牌 A 段的统一定长封装）。
func xxteaSeal(plain, key []byte) []byte {
	buf := make([]byte, 0, len(plain)+4+3)
	buf = append(buf, plain...)
	for len(buf)%4 != 0 {
		buf = append(buf, 0)
	}
	var lenBuf [4]byte
	binary.LittleEndian.PutUint32(lenBuf[:], uint32(len(plain)))
	buf = append(buf, lenBuf[:]...)
	return xxteaEncrypt(buf, key)
}

// xxteaOpen 是 xxteaSeal 的逆向：解密后按尾部的 LE32 长度截取明文。
func xxteaOpen(sealed, key []byte) ([]byte, error) {
	if len(sealed) == 0 || len(sealed)%4 != 0 {
		return nil, errors.New("xxtea 密文长度非法")
	}
	buf := xxteaDecrypt(sealed, key)
	if len(buf) < 4 {
		return nil, errors.New("xxtea 明文过短")
	}
	n := int(binary.LittleEndian.Uint32(buf[len(buf)-4:]))
	if n < 0 || n > len(buf)-4 {
		return nil, errors.New("xxtea 明文长度非法")
	}
	return buf[:n], nil
}

func xxteaEncrypt(data, key []byte) []byte {
	n := len(data) / 4
	if n < 2 {
		out := make([]byte, len(data))
		copy(out, data)
		return out
	}
	v := make([]uint32, n)
	for i := range v {
		v[i] = binary.LittleEndian.Uint32(data[i*4:])
	}
	k := xxteaKey(key)
	const delta = 0x9E3779B9
	rounds := 6 + 52/n
	var sum uint32
	z := v[n-1]
	for r := 0; r < rounds; r++ {
		sum += delta
		e := (sum >> 2) & 3
		for p := 0; p < n-1; p++ {
			y := v[p+1]
			mx := (((z >> 5) ^ (y << 2)) + ((y >> 3) ^ (z << 4))) ^ ((sum ^ y) + (k[(p&3)^int(e)] ^ z))
			v[p] += mx
			z = v[p]
		}
		y := v[0]
		mx := (((z >> 5) ^ (y << 2)) + ((y >> 3) ^ (z << 4))) ^ ((sum ^ y) + (k[((n-1)&3)^int(e)] ^ z))
		v[n-1] += mx
		z = v[n-1]
	}
	out := make([]byte, n*4)
	for i, x := range v {
		binary.LittleEndian.PutUint32(out[i*4:], x)
	}
	return out
}

func xxteaDecrypt(data, key []byte) []byte {
	n := len(data) / 4
	if n < 2 {
		out := make([]byte, len(data))
		copy(out, data)
		return out
	}
	v := make([]uint32, n)
	for i := range v {
		v[i] = binary.LittleEndian.Uint32(data[i*4:])
	}
	k := xxteaKey(key)
	const delta = 0x9E3779B9
	rounds := 6 + 52/n
	sum := uint32(rounds) * delta
	y := v[0]
	for r := 0; r < rounds; r++ {
		e := (sum >> 2) & 3
		for p := n - 1; p > 0; p-- {
			z := v[p-1]
			mx := (((z >> 5) ^ (y << 2)) + ((y >> 3) ^ (z << 4))) ^ ((sum ^ y) + (k[(p&3)^int(e)] ^ z))
			v[p] -= mx
			y = v[p]
		}
		z := v[n-1]
		mx := (((z >> 5) ^ (y << 2)) + ((y >> 3) ^ (z << 4))) ^ ((sum ^ y) + (k[int(e)] ^ z))
		v[0] -= mx
		y = v[0]
		sum -= delta
	}
	out := make([]byte, n*4)
	for i, x := range v {
		binary.LittleEndian.PutUint32(out[i*4:], x)
	}
	return out
}

func xxteaKey(key []byte) [4]uint32 {
	padded := make([]byte, 16)
	copy(padded, key)
	var k [4]uint32
	for i := range k {
		k[i] = binary.LittleEndian.Uint32(padded[i*4:])
	}
	return k
}

func zlibCompress(data []byte, level int) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := zlib.NewWriterLevel(&buf, level)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func zlibDecompress(data []byte) ([]byte, error) {
	zr, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(io.LimitReader(zr, 1<<20))
}
