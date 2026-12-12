param(
    [string]$Version = "0.1.0"
)

$ErrorActionPreference = "Stop"

$Root = Split-Path -Parent $PSScriptRoot
Push-Location $Root
try {
    New-Item -ItemType Directory -Force -Path "dist" | Out-Null

    $env:CGO_ENABLED = "0"

    Write-Host "Building dist/syncli.exe (Windows CLI)..."
    $env:GOOS = "windows"
    $env:GOARCH = "amd64"
    go build -trimpath -ldflags "-s -w -X main.version=$Version" -o "dist/syncli.exe" ./cmd/syncli

    Write-Host "Building dist/syncliw.exe (Windows GUI / Tray)..."
    go build -trimpath -ldflags "-s -w -H windowsgui -X main.version=$Version" -o "dist/syncliw.exe" ./cmd/syncli

    Write-Host "Building dist/syncli-linux-amd64 (Linux / Kubuntu)..."
    $env:GOOS = "linux"
    $env:GOARCH = "amd64"
    go build -trimpath -ldflags "-s -w -X main.version=$Version" -o "dist/syncli-linux-amd64" ./cmd/syncli

    Write-Host "Done! Artifacts in dist/:"
    Get-ChildItem dist | Format-Table Name, Length, LastWriteTime
}
finally {
    Remove-Item Env:GOOS -ErrorAction SilentlyContinue
    Remove-Item Env:GOARCH -ErrorAction SilentlyContinue
    Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
    Pop-Location
}
