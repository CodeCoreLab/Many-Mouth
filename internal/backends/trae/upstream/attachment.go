package upstream

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"html"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

const (
	AttachmentTextLimit = 20000
	AttachmentMaxBytes  = 20 * 1024 * 1024
	ooxmlEntryLimit     = 8 * 1024 * 1024
	pdfStreamLimit      = 4 * 1024 * 1024
	extractCacheLimit   = 128
)

var fileBlockTypes = map[string]bool{
	"file": true, "input_file": true, "document": true, "attachment": true,
}

var videoBlockTypes = map[string]bool{
	"video_url": true, "video": true, "input_video": true,
}

var mimeExtensions = map[string]string{
	"application/pdf": ".pdf", "text/plain": ".txt", "text/markdown": ".md",
	"text/csv": ".csv", "application/json": ".json", "application/zip": ".zip",
	"video/mp4": ".mp4", "video/quicktime": ".mov", "video/webm": ".webm",
	"audio/mpeg": ".mp3", "audio/wav": ".wav",
}

var ooxmlMimeTypes = map[string]bool{
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   true,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         true,
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": true,
}

var textualMimeTypes = map[string]bool{
	"application/json": true, "application/xml": true, "application/xhtml+xml": true,
	"application/yaml": true, "application/x-yaml": true, "application/javascript": true,
	"application/sql": true, "application/x-sh": true,
}

var (
	extractCacheMu sync.Mutex
	extractCache   = map[string]string{}
	extractOrder   []string
)

func cacheExtract(key string) (string, bool) {
	extractCacheMu.Lock()
	defer extractCacheMu.Unlock()
	if cached, ok := extractCache[key]; ok {
		return cached, true
	}
	return "", false
}

func storeExtract(key, text string) {
	extractCacheMu.Lock()
	defer extractCacheMu.Unlock()
	if _, ok := extractCache[key]; !ok {
		extractOrder = append(extractOrder, key)
	}
	extractCache[key] = text
	for len(extractOrder) > extractCacheLimit {
		oldest := extractOrder[0]
		extractOrder = extractOrder[1:]
		delete(extractCache, oldest)
	}
}

func isAttachmentBlockType(t string) bool {
	t = strings.ToLower(t)
	return fileBlockTypes[t] || videoBlockTypes[t]
}

// decodeDataURLAny 解出任意 MIME 的 data URL；仅支持 base64。
func decodeDataURLAny(value string) (string, []byte, bool) {
	if !strings.HasPrefix(value, "data:") || !strings.Contains(value, ";base64") {
		return "", nil, false
	}
	header, payload, ok := strings.Cut(value[5:], ",")
	if !ok {
		return "", nil, false
	}
	mime := strings.ToLower(strings.TrimSpace(strings.Split(header, ";")[0]))
	payload = strings.TrimSpace(payload)
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(payload)
		if err != nil {
			raw, err = decodeAnyBase64(payload)
		}
	}
	if err != nil || len(raw) == 0 {
		return "", nil, false
	}
	return mime, raw, true
}

// partDataURL 取出 ContentPart 里的内联内容 data URL。
func partDataURL(part model.ContentPart) string {
	isVideo := videoBlockTypes[strings.ToLower(part.Type)]
	if part.Data != "" {
		if strings.HasPrefix(part.Data, "data:") {
			return part.Data
		}
		mime := part.MimeType
		if mime == "" {
			mime = "application/octet-stream"
		}
		return "data:" + mime + ";base64," + part.Data
	}
	if part.ImageURL != "" {
		return part.ImageURL
	}
	if isVideo {
		return ""
	}
	return ""
}

// AttachmentText 把附件 ContentPart 转成文本，参考 ide_chat.py attachment_text。
func AttachmentText(part model.ContentPart, limit int) string {
	if limit <= 0 {
		limit = AttachmentTextLimit
	}
	blockType := strings.ToLower(part.Type)
	isVideo := videoBlockTypes[blockType]
	name := part.FileName
	dataURL := partDataURL(part)
	if !strings.HasPrefix(dataURL, "data:") {
		label := "附件"
		if isVideo {
			label = "视频"
		}
		if name == "" {
			name = "未命名"
		}
		return fmt.Sprintf("[%s %s：内容未内联，无法读取]", label, name)
	}
	sum := sha256.Sum256([]byte(dataURL))
	cacheKey := hex.EncodeToString(sum[:]) + "\x00" + name + "\x00" + strconv.Itoa(limit)
	if cached, ok := cacheExtract(cacheKey); ok {
		return cached
	}
	mime, raw, ok := decodeDataURLAny(dataURL)
	if !ok {
		label := "附件"
		if isVideo {
			label = "视频"
		}
		if name == "" {
			name = "未命名"
		}
		return fmt.Sprintf("[%s %s：内容无法解码]", label, name)
	}
	if name == "" {
		ext := mimeExtensions[mime]
		if ext == "" {
			ext = ".bin"
		}
		if isVideo {
			name = "video" + ext
		} else {
			name = "attachment" + ext
		}
	}
	mimeLabel := mime
	if mimeLabel == "" {
		mimeLabel = "未知类型"
	}
	var text string
	switch {
	case isVideo || strings.HasPrefix(mime, "video/") || strings.HasPrefix(mime, "audio/"):
		text = fmt.Sprintf("[视频 %s（%s，%d 字节）：当前通道不支持音视频输入]", name, mimeLabel, len(raw))
	case len(raw) > AttachmentMaxBytes:
		text = fmt.Sprintf("[附件 %s（%s，%d 字节）：文件过大，未读取内容]", name, mimeLabel, len(raw))
	case mime == "application/pdf" || strings.HasSuffix(strings.ToLower(name), ".pdf"):
		extracted := pdfText(raw, limit)
		if strings.TrimSpace(extracted) != "" {
			text = fmt.Sprintf("[附件 %s 的文字内容]\n%s", name, extracted)
		} else {
			text = fmt.Sprintf("[附件 %s（PDF）：未能提取到文字，可能是扫描件或加密文档]", name)
		}
	case isOfficeAttachment(name, mime):
		extracted := truncateRunes(officeText(raw, name), limit)
		if strings.TrimSpace(extracted) != "" {
			text = fmt.Sprintf("[附件 %s 的文字内容]\n%s", name, extracted)
		} else {
			text = fmt.Sprintf("[附件 %s（Office 文档）：未能提取到文字，可能是旧版格式或加密文档]", name)
		}
	case strings.HasPrefix(mime, "text/") || textualMimeTypes[mime]:
		decoded := strings.ToValidUTF8(string(raw), "\uFFFD")
		text = fmt.Sprintf("[附件 %s 的内容]\n%s", name, truncateRunes(decoded, limit))
	default:
		text = fmt.Sprintf("[附件 %s（%s，%d 字节）：该格式无法读取内容]", name, mimeLabel, len(raw))
	}
	storeExtract(cacheKey, text)
	return text
}

func truncateRunes(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}

// --- PDF 文本提取 ---

var (
	rePDFStream  = regexp.MustCompile(`stream\r?\n`)
	rePDFBFChar  = regexp.MustCompile(`(?s)beginbfchar(.*?)endbfchar`)
	rePDFBFRange = regexp.MustCompile(`(?s)beginbfrange(.*?)endbfrange`)
	reHexPair    = regexp.MustCompile(`<([0-9A-Fa-f]+)>\s*<([0-9A-Fa-f]+)>`)
	reBFRange    = regexp.MustCompile(`(?s)<([0-9A-Fa-f]+)>\s*<([0-9A-Fa-f]+)>\s*(?:<([0-9A-Fa-f]+)>|(\[[^\]]*\]))`)
	reHexToken   = regexp.MustCompile(`<([0-9A-Fa-f]+)>`)
	rePDFText    = regexp.MustCompile(`(?s)(\((?:\\.|[^\\()])*\)|<[0-9A-Fa-f\s]*>)\s*Tj|\[((?:[^\[\]\\]|\\.)*)\]\s*TJ`)
	rePDFPart    = regexp.MustCompile(`(?s)\((?:\\.|[^\\()])*\)|<[0-9A-Fa-f\s]*>`)
)

func pdfUnescape(raw []byte) string {
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); {
		ch := raw[i]
		if ch != '\\' {
			out = append(out, ch)
			i++
			continue
		}
		i++
		if i >= len(raw) {
			break
		}
		esc := raw[i]
		switch esc {
		case 'n':
			out = append(out, '\n')
			i++
		case 'r':
			out = append(out, '\r')
			i++
		case 't':
			out = append(out, '\t')
			i++
		case 'b':
			out = append(out, '\b')
			i++
		case 'f':
			out = append(out, '\f')
			i++
		case '(', ')', '\\':
			out = append(out, esc)
			i++
		case '\n', '\r':
			i++
			if esc == '\r' && i < len(raw) && raw[i] == '\n' {
				i++
			}
		default:
			if esc >= '0' && esc <= '7' {
				val := 0
				digits := 0
				for i < len(raw) && digits < 3 && raw[i] >= '0' && raw[i] <= '7' {
					val = val*8 + int(raw[i]-'0')
					i++
					digits++
				}
				out = append(out, byte(val&0xFF))
			} else {
				out = append(out, esc)
				i++
			}
		}
	}
	return strings.ToValidUTF8(string(out), "\uFFFD")
}

func pdfStreams(raw []byte) [][]byte {
	var streams [][]byte
	matches := rePDFStream.FindAllIndex(raw, -1)
	for _, idx := range matches {
		start := idx[1]
		endRel := bytes.Index(raw[start:], []byte("endstream"))
		if endRel < 0 {
			break
		}
		chunk := bytes.Trim(raw[start:start+endRel], "\r\n")
		data := chunk
		if zr, err := zlib.NewReader(bytes.NewReader(chunk)); err == nil {
			decoded, rerr := io.ReadAll(io.LimitReader(zr, pdfStreamLimit))
			_ = zr.Close()
			if rerr == nil {
				data = decoded
			}
		}
		streams = append(streams, data)
	}
	return streams
}

func decodeUTF16BE(raw []byte) string {
	if len(raw)%2 == 1 {
		raw = raw[:len(raw)-1]
	}
	runes := make([]rune, 0, len(raw)/2)
	for i := 0; i+1 < len(raw); i += 2 {
		runes = append(runes, rune(raw[i])<<8|rune(raw[i+1]))
	}
	return string(runes)
}

func hexBytes(value string) []byte {
	if len(value)%2 == 1 {
		value += "0"
	}
	raw, err := hex.DecodeString(value)
	if err != nil {
		return nil
	}
	return raw
}

func pdfCMap(text []byte) map[int]string {
	mapping := map[int]string{}
	for _, block := range rePDFBFChar.FindAllSubmatch(text, -1) {
		for _, pair := range reHexPair.FindAllSubmatch(block[1], -1) {
			src, err1 := strconv.ParseInt(string(pair[1]), 16, 32)
			dst := hexBytes(string(pair[2]))
			if err1 == nil && dst != nil {
				mapping[int(src)] = decodeUTF16BE(dst)
			}
		}
	}
	for _, block := range rePDFBFRange.FindAllSubmatch(text, -1) {
		for _, m := range reBFRange.FindAllSubmatch(block[1], -1) {
			low, err1 := strconv.ParseInt(string(m[1]), 16, 32)
			high, err2 := strconv.ParseInt(string(m[2]), 16, 32)
			if err1 != nil || err2 != nil || high < low || high-low > 0xFFFF {
				continue
			}
			if len(m[3]) > 0 {
				base := hexBytes(string(m[3]))
				if len(base) == 0 || len(base) > 4 {
					continue
				}
				start := 0
				for _, b := range base {
					start = start<<8 | int(b)
				}
				for code := int(low); code <= int(high); code++ {
					offset := code - int(low)
					val := start + offset
					buf := make([]byte, len(base))
					for i := len(base) - 1; i >= 0; i-- {
						buf[i] = byte(val)
						val >>= 8
					}
					mapping[code] = decodeUTF16BE(buf)
				}
			} else {
				items := reHexToken.FindAllSubmatch(m[4], -1)
				for i, code := range rangeInts(int(low), int(high)) {
					if i < len(items) {
						if dst := hexBytes(string(items[i][1])); dst != nil {
							mapping[code] = decodeUTF16BE(dst)
						}
					}
				}
			}
		}
	}
	return mapping
}

func rangeInts(low, high int) []int {
	if high < low {
		return nil
	}
	out := make([]int, 0, high-low+1)
	for i := low; i <= high; i++ {
		out = append(out, i)
	}
	return out
}

func pdfDecodeHex(token []byte, mapping map[int]string) string {
	body := regexp.MustCompile(`\s+`).ReplaceAll(token, nil)
	if len(body) >= 2 && body[0] == '<' {
		body = body[1 : len(body)-1]
	}
	data := hexBytes(string(body))
	if data == nil {
		return ""
	}
	if len(mapping) == 0 {
		return latin1String(data)
	}
	if len(data)%2 == 0 {
		wide := make([]int, 0, len(data)/2)
		for i := 0; i < len(data); i += 2 {
			wide = append(wide, int(data[i])<<8|int(data[i+1]))
		}
		all := true
		for _, code := range wide {
			if _, ok := mapping[code]; !ok {
				all = false
				break
			}
		}
		if all {
			var b strings.Builder
			for _, code := range wide {
				b.WriteString(mapping[code])
			}
			return b.String()
		}
	}
	allSingle := true
	for _, b := range data {
		if _, ok := mapping[int(b)]; !ok {
			allSingle = false
			break
		}
	}
	if allSingle {
		var b strings.Builder
		for _, v := range data {
			b.WriteString(mapping[int(v)])
		}
		return b.String()
	}
	var b strings.Builder
	if len(data)%2 == 0 {
		for i := 0; i < len(data); i += 2 {
			b.WriteString(mapping[int(data[i])<<8|int(data[i+1])])
		}
		return b.String()
	}
	for _, v := range data {
		b.WriteString(mapping[int(v)])
	}
	return b.String()
}

func latin1String(data []byte) string {
	runes := make([]rune, len(data))
	for i, b := range data {
		runes[i] = rune(b)
	}
	return string(runes)
}

func pdfText(raw []byte, limit int) string {
	streams := pdfStreams(raw)
	mapping := map[int]string{}
	for _, stream := range streams {
		if bytes.Contains(stream, []byte("begincmap")) {
			for k, v := range pdfCMap(stream) {
				mapping[k] = v
			}
		}
	}
	var pieces []string
	total := 0
	appendPiece := func(text string) bool {
		if strings.TrimSpace(text) == "" {
			return false
		}
		pieces = append(pieces, text)
		total += utf8.RuneCountInString(text)
		return total >= limit
	}
	for _, stream := range streams {
		if !bytes.Contains(stream, []byte("Tj")) && !bytes.Contains(stream, []byte("TJ")) {
			continue
		}
		for _, match := range rePDFText.FindAllSubmatch(stream, -1) {
			if len(match[1]) > 0 {
				token := match[1]
				var text string
				if bytes.HasPrefix(token, []byte("(")) {
					text = pdfUnescape(token[1 : len(token)-1])
				} else {
					text = pdfDecodeHex(bytes.TrimSpace(token), mapping)
				}
				if appendPiece(text) {
					return truncateRunes(strings.Join(pieces, " "), limit)
				}
			} else {
				for _, part := range rePDFPart.FindAll(match[2], -1) {
					var text string
					if bytes.HasPrefix(part, []byte("(")) {
						text = pdfUnescape(part[1 : len(part)-1])
					} else {
						text = pdfDecodeHex(part, mapping)
					}
					if appendPiece(text) {
						return truncateRunes(strings.Join(pieces, " "), limit)
					}
				}
			}
		}
	}
	return truncateRunes(strings.Join(pieces, " "), limit)
}

// --- Office (docx/xlsx/pptx) ---

var (
	reWTab    = regexp.MustCompile(`<w:tab[^>]*/>`)
	reWBr     = regexp.MustCompile(`<w:br[^>]*/>`)
	reParaEnd = regexp.MustCompile(`</(?:w:p|a:p|w:tr)>`)
	reCellEnd = regexp.MustCompile(`</(?:w:tc|a:tc)>`)
	reAnyTag  = regexp.MustCompile(`<[^>]+>`)
	reSlide   = regexp.MustCompile(`^ppt/slides/slide(\d+)\.xml$`)
	reSheet   = regexp.MustCompile(`^xl/worksheets/sheet\d+\.xml$`)
	reAT      = regexp.MustCompile(`(?s)<a:t[^>]*>(.*?)</a:t>`)
	reSI      = regexp.MustCompile(`(?s)<si>(.*?)</si>`)
	reRow     = regexp.MustCompile(`(?s)<row[^>]*>(.*?)</row>`)
	reCell    = regexp.MustCompile(`(?s)<c\b[^>]*>.*?</c>`)
	reCellT   = regexp.MustCompile(`<c\b[^>]*\bt="([^"]+)"`)
	reValue   = regexp.MustCompile(`(?s)<v>(.*?)</v>`)
	reInline  = regexp.MustCompile(`(?s)<is>(.*?)</is>`)
)

func xmlText(value []byte) string {
	text := strings.ToValidUTF8(string(value), "\uFFFD")
	text = reWTab.ReplaceAllString(text, "\t")
	text = reWBr.ReplaceAllString(text, "\n")
	text = reParaEnd.ReplaceAllString(text, "\n")
	text = reCellEnd.ReplaceAllString(text, "\t")
	text = reAnyTag.ReplaceAllString(text, "")
	return html.UnescapeString(text)
}

func zipEntry(reader *zip.Reader, name string) []byte {
	for _, f := range reader.File {
		if f.Name != name {
			continue
		}
		if f.UncompressedSize64 > ooxmlEntryLimit {
			return nil
		}
		rc, err := f.Open()
		if err != nil {
			return nil
		}
		defer rc.Close()
		data, err := io.ReadAll(io.LimitReader(rc, ooxmlEntryLimit))
		if err != nil {
			return nil
		}
		return data
	}
	return nil
}

func isOfficeAttachment(name, mime string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".docx") || strings.HasSuffix(lower, ".xlsx") ||
		strings.HasSuffix(lower, ".pptx") || ooxmlMimeTypes[mime]
}

func officeText(raw []byte, name string) string {
	reader, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return ""
	}
	suffix := ""
	if idx := strings.LastIndex(strings.ToLower(name), "."); idx >= 0 {
		suffix = strings.ToLower(name)[idx:]
	}
	switch suffix {
	case ".xlsx":
		return xlsxText(reader)
	case ".pptx":
		return pptxText(reader)
	default:
		return xmlText(zipEntry(reader, "word/document.xml"))
	}
}

func pptxText(reader *zip.Reader) string {
	type slideEntry struct {
		name  string
		index int
	}
	var slides []slideEntry
	for _, f := range reader.File {
		if m := reSlide.FindStringSubmatch(f.Name); len(m) == 2 {
			n, _ := strconv.Atoi(m[1])
			slides = append(slides, slideEntry{name: f.Name, index: n})
		}
	}
	sort.SliceStable(slides, func(i, j int) bool { return slides[i].index < slides[j].index })
	var b strings.Builder
	for _, slide := range slides {
		data := zipEntry(reader, slide.name)
		if len(data) == 0 {
			continue
		}
		text := strings.ToValidUTF8(string(data), "\uFFFD")
		for _, match := range reAT.FindAllStringSubmatch(text, -1) {
			value := strings.TrimSpace(html.UnescapeString(reAnyTag.ReplaceAllString(match[1], "")))
			if value != "" {
				b.WriteString(value)
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

func xlsxText(reader *zip.Reader) string {
	var shared []string
	if data := zipEntry(reader, "xl/sharedStrings.xml"); len(data) > 0 {
		text := strings.ToValidUTF8(string(data), "\uFFFD")
		for _, match := range reSI.FindAllStringSubmatch(text, -1) {
			shared = append(shared, html.UnescapeString(reAnyTag.ReplaceAllString(match[1], "")))
		}
	}
	var names []string
	for _, f := range reader.File {
		if reSheet.MatchString(f.Name) {
			names = append(names, f.Name)
		}
	}
	sort.Strings(names)
	var lines []string
	for _, name := range names {
		data := zipEntry(reader, name)
		if len(data) == 0 {
			continue
		}
		text := strings.ToValidUTF8(string(data), "\uFFFD")
		for _, row := range reRow.FindAllStringSubmatch(text, -1) {
			var cells []string
			for _, cell := range reCell.FindAllString(row[1], -1) {
				inline := reInline.FindStringSubmatch(cell)
				value := reValue.FindStringSubmatch(cell)
				kind := reCellT.FindStringSubmatch(cell)
				if inline != nil {
					cells = append(cells, html.UnescapeString(reAnyTag.ReplaceAllString(inline[1], "")))
				} else if kind != nil && kind[1] == "s" && value != nil {
					idx, err := strconv.Atoi(strings.TrimSpace(value[1]))
					if err == nil && idx >= 0 && idx < len(shared) {
						cells = append(cells, shared[idx])
					} else {
						cells = append(cells, "")
					}
				} else if value != nil {
					cells = append(cells, html.UnescapeString(value[1]))
				}
			}
			hasText := false
			for _, cell := range cells {
				if strings.TrimSpace(cell) != "" {
					hasText = true
					break
				}
			}
			if hasText {
				lines = append(lines, strings.Join(cells, "\t"))
			}
		}
	}
	return strings.Join(lines, "\n")
}
