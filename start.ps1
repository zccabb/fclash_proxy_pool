$ErrorActionPreference = 'Stop'

try {
    $projectDir = [IO.Path]::GetFullPath((Split-Path -Parent $MyInvocation.MyCommand.Path))
    $exePath = Join-Path $projectDir 'proxy-rotator-lan.exe'
    $settingsPath = Join-Path $projectDir 'settings.json'
    $logsDir = Join-Path $projectDir 'logs'
    $runDir = Join-Path $projectDir 'run'
    $pidPath = Join-Path $runDir 'service.pid'
    $serviceLog = Join-Path $logsDir 'service.log'
    $outputLog = Join-Path $logsDir 'output.log'
    $launcherLog = Join-Path $logsDir 'launcher.log'

    if (-not (Test-Path -LiteralPath $exePath -PathType Leaf)) { throw "Executable missing: $exePath" }
    if (-not (Test-Path -LiteralPath $settingsPath -PathType Leaf)) { throw "Settings missing: $settingsPath" }
    New-Item -ItemType Directory -Path $logsDir, $runDir -Force | Out-Null

    if (Test-Path -LiteralPath $pidPath -PathType Leaf) {
        $savedProcessId = 0
        $savedPidText = (Get-Content -LiteralPath $pidPath -Raw).Trim()
        if ([int]::TryParse($savedPidText, [ref]$savedProcessId)) {
            $existing = Get-Process -Id $savedProcessId -ErrorAction SilentlyContinue
            if ($null -ne $existing) {
                $existingPath = $existing.Path
                if ($existingPath -and [StringComparer]::OrdinalIgnoreCase.Equals([IO.Path]::GetFullPath($existingPath), $exePath)) {
                    Write-Host "Already running (PID $savedProcessId)."
                    exit 0
                }
                throw "PID file points to another process ($savedProcessId); refusing to start."
            }
        }
        Remove-Item -LiteralPath $pidPath -Force
    }

    $settings = Get-Content -LiteralPath $settingsPath -Raw -Encoding UTF8 | ConvertFrom-Json
    foreach ($name in @('controller', 'secret', 'upstreamProxy', 'listen', 'group')) {
        if ([string]::IsNullOrWhiteSpace([string]$settings.$name)) { throw "settings.json: $name is required" }
    }
    function Quote-Argument([string]$value) {
        # CommandLineToArgvW: double backslashes before quotes and the closing quote.
        $escaped = $value -replace '(\\*)"', '$1$1\"' -replace '(\\+)$', '$1$1'
        return '"' + $escaped + '"'
    }
    $serviceArguments = @(
        '-serve',
        '-api', (Quote-Argument ([string]$settings.controller)),
        '-proxy', (Quote-Argument ([string]$settings.upstreamProxy)),
        '-listen', (Quote-Argument ([string]$settings.listen)),
        '-group', (Quote-Argument ([string]$settings.group))
    )
    if (-not [string]::IsNullOrWhiteSpace([string]$settings.contains)) {
        $serviceArguments += @('-contains', (Quote-Argument ([string]$settings.contains)))
    }
    if (-not [string]::IsNullOrWhiteSpace([string]$settings.singaporeListen)) {
        if ([string]::IsNullOrWhiteSpace([string]$settings.singaporeContains)) { throw 'singaporeContains is required' }
        $serviceArguments += @('-sg-listen', (Quote-Argument ([string]$settings.singaporeListen)), '-sg-contains', (Quote-Argument ([string]$settings.singaporeContains)))
        if ($settings.singaporeGroup) { $serviceArguments += @('-sg-group', (Quote-Argument ([string]$settings.singaporeGroup))) }
        if ($settings.singaporeUpstreamProxy) { $serviceArguments += @('-sg-proxy', (Quote-Argument ([string]$settings.singaporeUpstreamProxy))) }
    }

    if ($settings.fixedListen -or $settings.fixedNode) {
        if ([string]::IsNullOrWhiteSpace([string]$settings.fixedListen) -or [string]::IsNullOrWhiteSpace([string]$settings.fixedNode)) {
            throw 'settings.json: configure fixedListen and fixedNode together'
        }
        $serviceArguments += @('-fixed-listen', (Quote-Argument ([string]$settings.fixedListen)), '-fixed-node', (Quote-Argument ([string]$settings.fixedNode)))
    }

    $stamp = Get-Date -Format 'yyyyMMdd-HHmmss-fff'
    foreach ($logFile in @($serviceLog, $outputLog)) {
        if ((Test-Path -LiteralPath $logFile -PathType Leaf) -and (Get-Item -LiteralPath $logFile).Length -gt 0) {
            $backup = Join-Path $logsDir (('{0}-{1}.log' -f [IO.Path]::GetFileNameWithoutExtension($logFile), $stamp))
            Copy-Item -LiteralPath $logFile -Destination $backup
        }
    }

    $previousSecret = $env:MIHOMO_SECRET
    try {
        $env:MIHOMO_SECRET = [string]$settings.secret
        $serviceProcess = Start-Process -FilePath $exePath -ArgumentList ($serviceArguments -join ' ') -WorkingDirectory $projectDir -RedirectStandardOutput $outputLog -RedirectStandardError $serviceLog -WindowStyle Hidden -PassThru
    } finally {
        $env:MIHOMO_SECRET = $previousSecret
    }
    Start-Sleep -Milliseconds 900
    $serviceProcess.Refresh()
    if ($serviceProcess.HasExited) {
        $details = if (Test-Path -LiteralPath $serviceLog) { (Get-Content -LiteralPath $serviceLog -Tail 8) -join ' | ' } else { 'No service log.' }
        throw "Service exited immediately (code $($serviceProcess.ExitCode)): $details"
    }
    Set-Content -LiteralPath $pidPath -Value $serviceProcess.Id -NoNewline -Encoding ASCII
    $singaporeReady = $false
    if ($settings.singaporeListen) {
        $marker = 'preferFirst=true'
        $singaporeReady = [bool](Select-String -LiteralPath $serviceLog -Pattern $marker -SimpleMatch -Quiet -ErrorAction SilentlyContinue)
    }
    $message = '{0} START pid={1} listen={2} singaporeListen={3} singaporeReady={4}' -f (Get-Date -Format o), $serviceProcess.Id, $settings.listen, $settings.singaporeListen, $singaporeReady
    Add-Content -LiteralPath $launcherLog -Value $message -Encoding UTF8
    Write-Host "Started proxy service (PID $($serviceProcess.Id))."
    Write-Host "Listen: $($settings.listen)"
    if ($settings.singaporeListen -and $singaporeReady) {
        Write-Host "Singapore: $($settings.singaporeListen)"
    } elseif ($settings.singaporeListen) {
        Write-Warning "Singapore port $($settings.singaporeListen) is unavailable. Check the startup error in logs/service.log."
    }
    Write-Host "Log: $serviceLog"
} catch {
    [Console]::Error.WriteLine('Start failed: ' + $_.Exception.Message)
    exit 1
}
