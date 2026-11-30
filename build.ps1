param([string]$ConfigPath = (Join-Path $PSScriptRoot 'settings.example.json'))

$ErrorActionPreference = 'Stop'
$config = (Get-Item -LiteralPath $ConfigPath).FullName
Push-Location $PSScriptRoot
try {
    $version = (Get-Content -LiteralPath 'VERSION.txt' -Raw).Trim()
    $dist = Join-Path $PSScriptRoot 'dist'
    New-Item -ItemType Directory -Path $dist -Force | Out-Null
    $exe = Join-Path $dist 'proxy-rotator-lan.exe'
    if ((go env GOOS) -ne 'windows' -or (go env GOARCH) -ne 'amd64') {
        throw 'Build with GOOS=windows and GOARCH=amd64.'
    }
    go build -buildvcs=false -trimpath -ldflags="-s -w" -o $exe .
    if ($LASTEXITCODE -ne 0) { throw 'go build failed' }
    $defaults = Join-Path $dist 'regions.default.json'
    Copy-Item -LiteralPath 'regions.json' -Destination $defaults -Force
    $files = @($exe, $defaults, 'start.cmd', 'stop.cmd', 'start.ps1', 'stop.ps1',
        'flclash-override.js', 'mihomo-listener-snippet.yaml', 'README.md', 'VERSION.txt')
    $archive = Join-Path $dist "fclash-proxy-pool-v$version-windows-amd64.zip"
    Compress-Archive -LiteralPath $files -DestinationPath $archive -Force
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    $zip = [IO.Compression.ZipFile]::Open($archive, [IO.Compression.ZipArchiveMode]::Update)
    try {
        [IO.Compression.ZipFileExtensions]::CreateEntryFromFile($zip, $config, 'settings.json') | Out-Null
    } finally {
        $zip.Dispose()
    }
    Get-FileHash -LiteralPath $archive -Algorithm SHA256
} finally {
    Pop-Location
}
