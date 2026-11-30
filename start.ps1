param([switch]$OpenBrowser)
$ErrorActionPreference = 'Stop'

function Open-ManagementPage([string]$address, [string]$directory) {
    $url = "http://$address/"
    try {
        $uri = [uri]$url
        if ($uri.HostNameType -notin @('IPv4','IPv6') -or $uri.UserInfo -or $uri.PathAndQuery -ne '/' -or $uri.Fragment) {
            throw 'Expected a management IP address and port.'
        }
        if ($uri.DnsSafeHost -eq '0.0.0.0') { $uri = [uri]("http://127.0.0.1:{0}/" -f $uri.Port) }
        if ($uri.DnsSafeHost -eq '::') { $uri = [uri]("http://[::1]:{0}/" -f $uri.Port) }
        $url = $uri.AbsoluteUri
        $shortcut = Join-Path $directory 'open-admin.url'
        Set-Content -LiteralPath $shortcut -Encoding ASCII -Value @('[InternetShortcut]', "URL=$($uri.AbsoluteUri)")
        for ($attempt = 0; $attempt -lt 10; $attempt++) {
            $probe = [Net.HttpWebRequest]::Create($uri)
            $probe.Proxy = $null
            $probe.Timeout = 500
            $probe.AllowAutoRedirect = $false
            try {
                $response = $probe.GetResponse()
                $response.Close()
                break
            } catch [Net.WebException] {
                if ($_.Exception.Response) { $_.Exception.Response.Close() }
                if ($attempt -eq 9) { throw 'Management page did not respond yet.' }
                Start-Sleep -Milliseconds 200
            }
        }
        Start-Process -FilePath $uri.AbsoluteUri
    } catch {
        Write-Warning "$($_.Exception.Message) Open the management page manually: $url"
    }
}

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
    $settings = Get-Content -LiteralPath $settingsPath -Raw -Encoding UTF8 | ConvertFrom-Json
    $adminAddress = if ($settings.adminListen) { [string]$settings.adminListen } else { '127.0.0.1:18100' }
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
                    if ($OpenBrowser) {
                        $lastStart = Get-Content -LiteralPath $launcherLog -Tail 1 -ErrorAction SilentlyContinue
                        if ($lastStart -match " START pid=$savedProcessId admin=(\S+)$") { $adminAddress = $Matches[1] }
                        Open-ManagementPage $adminAddress $projectDir
                    }
                    exit 0
                }
                throw "PID file points to another process ($savedProcessId); refusing to start."
            }
        }
        Remove-Item -LiteralPath $pidPath -Force
    }

    foreach ($name in @('controller', 'secret', 'upstreamProxy', 'listen', 'group')) {
        if ([string]::IsNullOrWhiteSpace([string]$settings.$name)) { throw "settings.json: $name is required" }
    }
    function Quote-Argument([string]$value) {
        # CommandLineToArgvW: double backslashes before quotes and the closing quote.
        $escaped = $value -replace '(\\*)"', '$1$1\"' -replace '(\\+)$', '$1$1'
        return '"' + $escaped + '"'
    }
    $regionsFile = Join-Path $projectDir 'regions.json'
    if (-not (Test-Path -LiteralPath $regionsFile)) { $regionsFile = Join-Path $projectDir 'regions.default.json' }
    $serviceArguments = @(
        '-serve',
        '-admin', (Quote-Argument $adminAddress),
        '-regions', (Quote-Argument $regionsFile),
        '-api', (Quote-Argument ([string]$settings.controller)),
        '-proxy', (Quote-Argument ([string]$settings.upstreamProxy)),
        '-listen', (Quote-Argument ([string]$settings.listen)),
        '-group', (Quote-Argument ([string]$settings.group))
    )
    if (-not [string]::IsNullOrWhiteSpace([string]$settings.contains)) {
        $serviceArguments += @('-contains', (Quote-Argument ([string]$settings.contains)))
    }
    if (-not [string]::IsNullOrWhiteSpace([string]$settings.singaporeListen)) {
        $serviceArguments += @('-sg-listen', (Quote-Argument ([string]$settings.singaporeListen)))
        if ($settings.singaporeRegex) {
            $serviceArguments += @('-sg-regex', (Quote-Argument ([string]$settings.singaporeRegex)))
        } elseif ($settings.singaporeContains) {
            $serviceArguments += @('-sg-contains', (Quote-Argument ([string]$settings.singaporeContains)))
        } else { throw 'singaporeContains or singaporeRegex is required' }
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
    $message = '{0} START pid={1} admin={2}' -f (Get-Date -Format o), $serviceProcess.Id, $adminAddress
    Add-Content -LiteralPath $launcherLog -Value $message -Encoding UTF8
    Write-Host "Started proxy service (PID $($serviceProcess.Id))."
    Write-Host "Management listener: $adminAddress"
    Write-Host "Log: $serviceLog"
    if ($OpenBrowser) { Open-ManagementPage $adminAddress $projectDir }
} catch {
    [Console]::Error.WriteLine('Start failed: ' + $_.Exception.Message)
    exit 1
}
