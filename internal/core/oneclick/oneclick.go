package oneclick

import (
	"encoding/base64"
	"errors"
	"strings"
)

// BuildBat 生成内嵌登录 helper 的单文件 Windows 启动脚本。
func BuildBat(relay, code string, helperSource []byte) ([]byte, error) {
	if len(helperSource) == 0 {
		return nil, errors.New("helper source is empty")
	}
	encoded := base64.StdEncoding.EncodeToString(helperSource)
	lines := make([]string, 0, (len(encoded)+75)/76)
	for index := 0; index < len(encoded); index += 76 {
		end := index + 76
		if end > len(encoded) {
			end = len(encoded)
		}
		lines = append(lines, "echo "+encoded[index:end])
	}
	payload := strings.Join(lines, "\n")
	bat := "@echo off\n" +
		"chcp 65001 >nul\n" +
		"setlocal EnableExtensions\n" +
		"set \"RELAY=" + relay + "\"\n" +
		"set \"CODE=" + code + "\"\n" +
		"set \"TMPDIR=%TEMP%\\TraeMouthLogin-%RANDOM%%RANDOM%\"\n" +
		"mkdir \"%TMPDIR%\" >nul 2>nul\n" +
		"> \"%TMPDIR%\\helper.b64\" (\n" +
		payload + "\n" +
		")\n" +
		"certutil -decode \"%TMPDIR%\\helper.b64\" \"%TMPDIR%\\login_helper.py\" >nul 2>nul\n" +
		"if not exist \"%TMPDIR%\\login_helper.py\" (\n" +
		"    echo [x] Helper extraction failed.\n" +
		"    pause\n" +
		"    exit /b 1\n" +
		")\n" +
		"rem 微软商店的 python 占位符也会被 where 找到，必须实际运行一次才能确认\n" +
		"python -c \"import sys\" >nul 2>nul\n" +
		"if not errorlevel 1 (\n" +
		"    set \"PY=python\"\n" +
		") else (\n" +
		"    py -3 -c \"import sys\" >nul 2>nul\n" +
		"    if errorlevel 1 (\n" +
		"        echo [x] Python 3 not found. Install Python 3.10+ and enable \"Add Python to PATH\".\n" +
		"        pause\n" +
		"        exit /b 1\n" +
		"    )\n" +
		"    set \"PY=py -3\"\n" +
		")\n" +
		"%PY% \"%TMPDIR%\\login_helper.py\" --relay \"%RELAY%\" --code \"%CODE%\"\n" +
		"set \"RC=%ERRORLEVEL%\"\n" +
		"if not \"%RC%\"==\"0\" (\n" +
		"    echo [x] Helper exited with code %RC%\n" +
		"    pause\n" +
		")\n" +
		"rmdir /s /q \"%TMPDIR%\" >nul 2>nul\n" +
		"exit /b %RC%\n"
	return []byte(strings.ReplaceAll(bat, "\n", "\r\n")), nil
}
