$ErrorActionPreference = 'Stop'
$here = Split-Path -Parent $MyInvocation.MyCommand.Path
$root = Split-Path -Parent $here
$plan = $root
$payload = Join-Path $here 'payload'
New-Item -ItemType Directory -Force -Path $payload | Out-Null

$env:GOOS = 'windows'
$env:GOARCH = 'amd64'
$env:CGO_ENABLED = '0'
Push-Location $plan
try {
  & go build -trimpath -ldflags '-s -w -H=windowsgui' -o (Join-Path $payload 'ManyMouth.exe') ./cmd/gateway
  if ($LASTEXITCODE -ne 0) { throw 'gateway build failed' }
  & go build -trimpath -ldflags '-s -w -H=windowsgui' -o (Join-Path $payload 'updater.exe') ./cmd/updater
  if ($LASTEXITCODE -ne 0) { throw 'updater build failed' }
} finally {
  Pop-Location
}

$verFile = Join-Path $plan 'VERSION'
if (Test-Path $verFile) {
  Copy-Item $verFile (Join-Path $payload 'VERSION') -Force
} elseif (-not (Test-Path (Join-Path $payload 'VERSION'))) {
  Set-Content -Path (Join-Path $payload 'VERSION') -Value '0.1' -Encoding ascii
}

# SHA-256 of payload exe, installer verifies the written file against it
$hash = (Get-FileHash -Path (Join-Path $payload 'ManyMouth.exe') -Algorithm SHA256).Hash.ToLower()
if ($hash.Length -ne 64) { throw 'payload sha256 failed' }
Set-Content -Path (Join-Path $payload 'SHA256') -Value $hash -Encoding ascii -NoNewline
Write-Output ('payload ready: ' + (Join-Path $payload 'ManyMouth.exe') + ' sha256=' + $hash)
