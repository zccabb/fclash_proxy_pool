$ErrorActionPreference = 'Stop'

try {
    $projectDir = [IO.Path]::GetFullPath((Split-Path -Parent $MyInvocation.MyCommand.Path))
    $exePath = Join-Path $projectDir 'proxy-rotator-lan.exe'
    $pidPath = Join-Path (Join-Path $projectDir 'run') 'service.pid'
    $logsDir = Join-Path $projectDir 'logs'
    $launcherLog = Join-Path $logsDir 'launcher.log'
    if (-not (Test-Path -LiteralPath $pidPath -PathType Leaf)) {
        Write-Host 'Proxy service is not running (no PID file).'
        exit 0
    }
    $serviceProcessId = 0
    $savedPidText = (Get-Content -LiteralPath $pidPath -Raw).Trim()
    if (-not [int]::TryParse($savedPidText, [ref]$serviceProcessId)) { throw 'PID file is invalid; refusing to stop a process.' }
    $serviceProcess = Get-Process -Id $serviceProcessId -ErrorAction SilentlyContinue
    if ($null -eq $serviceProcess) {
        Remove-Item -LiteralPath $pidPath -Force
        Write-Host 'Proxy service was already stopped.'
        exit 0
    }
    $runningPath = $serviceProcess.Path
    if (-not $runningPath -or -not [StringComparer]::OrdinalIgnoreCase.Equals([IO.Path]::GetFullPath($runningPath), $exePath)) {
        throw "PID $serviceProcessId does not belong to this folder's proxy executable; refusing to stop it."
    }
    Stop-Process -Id $serviceProcessId -ErrorAction Stop
    Remove-Item -LiteralPath $pidPath -Force
    New-Item -ItemType Directory -Path $logsDir -Force | Out-Null
    $message = '{0} STOP pid={1}' -f (Get-Date -Format o), $serviceProcessId
    Add-Content -LiteralPath $launcherLog -Value $message -Encoding UTF8
    Write-Host "Stopped proxy service (PID $serviceProcessId)."
} catch {
    [Console]::Error.WriteLine('Stop failed: ' + $_.Exception.Message)
    exit 1
}
