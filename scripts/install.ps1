# sdr-voter installer for Windows (amd64)
# Supports both:
#   1) Local installation from an extracted release zip (run .\install.ps1)
#   2) Standalone installation by downloading the Windows release archive from GitHub

[CmdletBinding()]
param(
    [string]$Version = "latest",
    [string]$Repo = "ne0phaze/sdr-voter",
    [string]$InstallDir = (Join-Path $env:LOCALAPPDATA "sdr-voter"),
    [switch]$NoPath,
    [switch]$Configure,
    [switch]$NonInteractive,
    [switch]$SkipRtlSdr,
    [switch]$CheckDeps,
    [switch]$DryRun
)

$ErrorActionPreference = "Stop"

function Write-Log([string]$Msg) {
    Write-Host "[sdr-voter-install] $Msg"
}

function Test-Dependencies([string]$TargetDir) {
    Write-Log "Dependency check:"
    foreach ($tool in @("rtl_tcp.exe", "rtl_sdr.exe", "rtlsdr.dll")) {
        $inDir = Join-Path $TargetDir $tool
        $inPath = Get-Command $tool -ErrorAction SilentlyContinue
        if (Test-Path $inDir) {
            Write-Host ("  [OK]      {0,-14} ({1})" -f $tool, $inDir)
        } elseif ($inPath) {
            Write-Host ("  [OK]      {0,-14} ({1})" -f $tool, $inPath.Source)
        } else {
            Write-Host ("  [MISSING] {0,-14} (downloaded from official rtlsdrblog/rtl-sdr-blog release for local USB RTL-SDR)" -f $tool)
        }
    }
    try {
        $usb = Get-PnpDevice -ErrorAction SilentlyContinue | Where-Object { $_.InstanceId -match "VID_0BDA&PID_283" }
        if ($usb) {
            Write-Host ("  [OK]      {0,-14} (RTL-SDR USB device detected; ensure WinUSB driver via Zadig)" -f "usb_dongle")
        } else {
            Write-Host ("  [INFO]    {0,-14} (no RTL-SDR USB dongle currently detected)" -f "usb_dongle")
        }
    } catch { }
}

function Escape-TomlString([string]$Val) {
    $escaped = $Val.Replace('\', '\\').Replace('"', '\"')
    return '"' + $escaped + '"'
}

function Set-TomlKey([string]$FilePath, [string]$Section, [string]$Key, [string]$RawValue) {
    $lines = Get-Content -Path $FilePath
    $out = New-Object System.Collections.Generic.List[string]
    $inSec = $false
    $replaced = $false
    foreach ($line in $lines) {
        if ($line -match '^\s*\[([^\]]+)\]\s*$') {
            if ($inSec -and -not $replaced) {
                $out.Add("$Key = $RawValue")
                $replaced = $true
            }
            $inSec = ($Matches[1].Trim() -eq $Section)
            $out.Add($line)
            continue
        }
        if ($inSec -and -not $replaced -and $line -match "^\s*$([regex]::Escape($Key))\s*=") {
            $out.Add("$Key = $RawValue")
            $replaced = $true
            continue
        }
        $out.Add($line)
    }
    if ($inSec -and -not $replaced) {
        $out.Add("$Key = $RawValue")
    }
    Set-Content -Path $FilePath -Value $out -Encoding UTF8
}

function Read-Default([string]$Prompt, [string]$Default) {
    $val = Read-Host "$Prompt [$Default]"
    if ([string]::IsNullOrWhiteSpace($val)) { return $Default }
    return $val.Trim()
}

function Read-SecretPlain([string]$Prompt) {
    $sec = Read-Host $Prompt -AsSecureString
    $bstr = [System.Runtime.InteropServices.Marshal]::SecureStringToBSTR($sec)
    try { return [System.Runtime.InteropServices.Marshal]::PtrToStringAuto($bstr) }
    finally { [System.Runtime.InteropServices.Marshal]::ZeroFreeBSTR($bstr) }
}

function Invoke-InteractiveSetup([string]$CfgPath, [bool]$HadExisting) {
    Write-Host ""
    Write-Log "=== Interactive Initial Setup ($CfgPath) ==="
    Write-Log "Tip: Press Enter to keep defaults, or skip and configure frequency/PL/Voter visually"
    Write-Log "     in the Web Console (http://127.0.0.1:8080) using the built-in 21,000+ Repeater Directory."
    if ($HadExisting -and -not $Configure) {
        $ans = Read-Host "Existing config found. Reconfigure defaults interactively? [y/N]"
        if ($ans -notmatch '^(y|yes)$') { return }
    } else {
        $ans = Read-Host "Configure receiver frequency, voter credentials, and Web GUI now? [Y/n]"
        if ($ans -match '^(n|no)$') { return }
    }

    $backend = Read-Default "SDR backend (rtlsdr / rtl_tcp / synth)" "rtlsdr"
    $freqIn = Read-Default "RX Frequency in MHz (e.g. 146.520) or Hz" "146.520"
    $freqNum = [double]$freqIn
    $freqHz = if ($freqNum -lt 1000000) { [int64][math]::Round($freqNum * 1000000) } else { [int64][math]::Round($freqNum) }
    $ctcssIn = Read-Default "PL / CTCSS tone in Hz (0 for noise squelch only)" "100.0"
    $webListen = Read-Default "Web GUI listen address" "127.0.0.1:8080"

    Set-TomlKey $CfgPath "sdr" "backend" (Escape-TomlString $backend)
    Set-TomlKey $CfgPath "sdr" "frequency_hz" "$freqHz"
    if ($backend -in @("rtlsdr", "rtl_tcp")) {
        Set-TomlKey $CfgPath "sdr" "sample_rate_hz" "288000"
    }
    if ($backend -eq "rtl_tcp") {
        $tcpAddr = Read-Default "Remote rtl_tcp server address (host:port)" "127.0.0.1:1234"
        Set-TomlKey $CfgPath "sdr" "rtl_tcp_addr" (Escape-TomlString $tcpAddr)
    }

    if ([double]$ctcssIn -gt 0) {
        Set-TomlKey $CfgPath "squelch" "mode" '"ctcss"'
        Set-TomlKey $CfgPath "squelch" "ctcss_hz" "$ctcssIn"
    } else {
        Set-TomlKey $CfgPath "squelch" "mode" '"noise"'
        Set-TomlKey $CfgPath "squelch" "ctcss_hz" "0.0"
    }

    Set-TomlKey $CfgPath "telemetry" "web_enabled" "true"
    Set-TomlKey $CfgPath "telemetry" "web_listen" (Escape-TomlString $webListen)

    $vAns = Read-Host "Configure AllStarLink chan_voter connection now? [Y/n]"
    if ($vAns -notmatch '^(n|no)$') {
        $vHost = Read-Default "Voter Server IP / Host" "127.0.0.1"
        $vPort = Read-Default "Voter UDP Port (ASL3: 1667, ASL2: 667)" "1667"
        $vCPass = Read-SecretPlain "Voter Client Password (from voter.conf; input hidden)"
        $vHPass = Read-SecretPlain "Voter Host Password (optional, press Enter to skip; input hidden)"

        Set-TomlKey $CfgPath "voter" "enabled" "true"
        Set-TomlKey $CfgPath "voter" "host" (Escape-TomlString $vHost)
        Set-TomlKey $CfgPath "voter" "port" "$vPort"
        Set-TomlKey $CfgPath "voter" "client_password" (Escape-TomlString $vCPass)
        Set-TomlKey $CfgPath "voter" "host_password" (Escape-TomlString $vHPass)
    } else {
        Set-TomlKey $CfgPath "voter" "enabled" "false"
    }

    Write-Log "Saved configuration to $CfgPath."
}

if ($CheckDeps) {
    Test-Dependencies $InstallDir
    return
}

$arch = "amd64"
$procArch = $env:PROCESSOR_ARCHITECTURE
Write-Log "Detected Windows host (PROCESSOR_ARCHITECTURE=$procArch), selecting target: windows/$arch"

$scriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$tmpDir = $null

try {
    $srcDir = $null
    $localExe = Join-Path $scriptDir "sdr-voter.exe"
    $repoExe = Join-Path (Split-Path -Parent $scriptDir) "dist\sdr-voter-windows-amd64.exe"

    if (Test-Path $localExe) {
        $srcDir = $scriptDir
        Write-Log "Using local extracted release files in $srcDir"
    }
    elseif (Test-Path $repoExe) {
        $tmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("sdr-voter-install-" + [guid]::NewGuid().ToString("N"))
        New-Item -ItemType Directory -Path $tmpDir -Force | Out-Null
        Copy-Item $repoExe (Join-Path $tmpDir "sdr-voter.exe")
        Copy-Item (Join-Path (Split-Path -Parent $scriptDir) "configs\sdr-voter.example.toml") (Join-Path $tmpDir "sdr-voter.example.toml")
        Copy-Item (Join-Path $scriptDir "uninstall.ps1") (Join-Path $tmpDir "uninstall.ps1")
        $srcDir = $tmpDir
        Write-Log "Using local repository build for windows/$arch"
    }
    else {
        $assetPattern = if ($Version -eq "latest") { "sdr-voter-*-windows-$arch.zip" } else { "sdr-voter-$Version-windows-$arch.zip" }
        if ($DryRun) {
            Write-Log "[dry-run] Would download $assetPattern from github.com/$Repo (version=$Version)"
        }
        else {
            $tmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("sdr-voter-install-" + [guid]::NewGuid().ToString("N"))
            New-Item -ItemType Directory -Path $tmpDir -Force | Out-Null
            Write-Log "Downloading $assetPattern from github.com/$Repo ($Version)..."

            $ghCmd = Get-Command gh -ErrorAction SilentlyContinue
            $zipPath = $null
            if ($ghCmd) {
                $ghArgs = @("release", "download")
                if ($Version -ne "latest") { $ghArgs += $Version }
                $ghArgs += @("--repo", $Repo, "--pattern", $assetPattern, "--dir", $tmpDir)
                & gh @ghArgs
                $zipFile = Get-ChildItem -Path $tmpDir -Filter "sdr-voter-*-windows-$arch.zip" | Select-Object -First 1
                if ($zipFile) { $zipPath = $zipFile.FullName }
            }

            if (-not $zipPath) {
                $apiUrl = if ($Version -eq "latest") {
                    "https://api.github.com/repos/$Repo/releases/latest"
                } else {
                    "https://api.github.com/repos/$Repo/releases/tags/$Version"
                }
                $headers = @{ "Accept" = "application/vnd.github+json"; "User-Agent" = "sdr-voter-installer" }
                if ($env:GITHUB_TOKEN) {
                    $headers["Authorization"] = "Bearer $($env:GITHUB_TOKEN)"
                }
                $release = Invoke-RestMethod -Uri $apiUrl -Headers $headers
                $asset = $release.assets | Where-Object { $_.name -like "*windows-$arch.zip" } | Select-Object -First 1
                if (-not $asset) {
                    throw "Could not find windows-$arch.zip asset in release $Version."
                }
                $zipPath = Join-Path $tmpDir $asset.name
                $dlHeaders = @{ "Accept" = "application/octet-stream"; "User-Agent" = "sdr-voter-installer" }
                if ($env:GITHUB_TOKEN) {
                    $dlHeaders["Authorization"] = "Bearer $($env:GITHUB_TOKEN)"
                }
                Invoke-WebRequest -Uri $asset.url -Headers $dlHeaders -OutFile $zipPath
            }

            $extractDir = Join-Path $tmpDir "extracted"
            Expand-Archive -Path $zipPath -DestinationPath $extractDir -Force
            $foundExe = Get-ChildItem -Path $extractDir -Filter "sdr-voter.exe" -Recurse | Select-Object -First 1
            if (-not $foundExe) {
                throw "Extracted archive did not contain sdr-voter.exe."
            }
            $srcDir = $foundExe.DirectoryName
        }
    }

    if ($DryRun) {
        Write-Log "[dry-run] Would install binary -> $(Join-Path $InstallDir 'sdr-voter.exe')"
        Write-Log "[dry-run] Would install config -> $(Join-Path $InstallDir 'sdr-voter.toml') (if absent)"
        Write-Log "[dry-run] Would install uninstaller -> $(Join-Path $InstallDir 'uninstall.ps1')"
        if (-not $NoPath) {
            Write-Log "[dry-run] Would add $InstallDir to user PATH"
        }
        return
    }

    New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    Copy-Item (Join-Path $srcDir "sdr-voter.exe") (Join-Path $InstallDir "sdr-voter.exe") -Force
    Write-Log "Installed binary: $(Join-Path $InstallDir 'sdr-voter.exe')"

    # Install Windows RTL-SDR utilities (rtl_tcp.exe / rtlsdr.dll) directly from upstream rtlsdrblog/rtl-sdr-blog release
    $rtlTcpDest = Join-Path $InstallDir "rtl_tcp.exe"
    $rtlTcpInPath = Get-Command "rtl_tcp.exe" -ErrorAction SilentlyContinue
    if (-not $SkipRtlSdr -and -not (Test-Path $rtlTcpDest) -and -not $rtlTcpInPath) {
        $doDownloadRtl = $true
        if (-not $NonInteractive) {
            Write-Host ""
            $dlAns = Read-Host "Download Windows RTL-SDR utilities (rtl_tcp.exe / rtlsdr.dll) directly from rtlsdrblog/rtl-sdr-blog? [Y/n]"
            if ($dlAns -match '^(n|no)$') { $doDownloadRtl = $false }
        }
        if ($doDownloadRtl) {
            $rtlUrl = "https://github.com/rtlsdrblog/rtl-sdr-blog/releases/download/V1.4.0/Release.zip"
            $rtlExpectedHash = "7EF33F1304647F65E5E0FDE43637A73D54F076E91E651A3CECC4F55A17FD9815"
            $rtlTmp = Join-Path ([System.IO.Path]::GetTempPath()) ("rtlsdr-blog-" + [guid]::NewGuid().ToString("N"))
            try {
                New-Item -ItemType Directory -Path $rtlTmp -Force | Out-Null
                $rtlZip = Join-Path $rtlTmp "Release.zip"
                Write-Log "Downloading RTL-SDR utilities from $rtlUrl ..."
                Invoke-WebRequest -Uri $rtlUrl -Headers @{ "User-Agent" = "sdr-voter-installer" } -OutFile $rtlZip
                $actualHash = (Get-FileHash -Path $rtlZip -Algorithm SHA256).Hash.ToUpperInvariant()
                if ($actualHash -ne $rtlExpectedHash) {
                    throw "SHA-256 mismatch for RTL-SDR Release.zip (expected $rtlExpectedHash, got $actualHash)"
                }
                $rtlExtract = Join-Path $rtlTmp "out"
                Expand-Archive -Path $rtlZip -DestinationPath $rtlExtract -Force
                foreach ($helper in @("rtl_tcp.exe", "rtl_sdr.exe", "rtl_test.exe", "rtlsdr.dll", "pthreadVC2.dll", "msvcr100.dll")) {
                    $srcHelper = Join-Path $rtlExtract "x64\$helper"
                    if (Test-Path $srcHelper) {
                        Copy-Item $srcHelper (Join-Path $InstallDir $helper) -Force
                    }
                }
                Write-Log "Installed Windows RTL-SDR utilities from rtlsdrblog/rtl-sdr-blog (V1.4.0)."
            } catch {
                Write-Warning "Could not download RTL-SDR utilities automatically: $_"
                Write-Warning "You can download them manually from https://github.com/rtlsdrblog/rtl-sdr-blog/releases and extract x64\*.exe,*.dll into $InstallDir"
            } finally {
                if (Test-Path $rtlTmp) { Remove-Item -Path $rtlTmp -Recurse -Force -ErrorAction SilentlyContinue }
            }
        }
    }

    $exampleCfg = Join-Path $srcDir "sdr-voter.example.toml"
    $hadExisting = $false
    $activeCfg = Join-Path $InstallDir "sdr-voter.toml"
    if (Test-Path $exampleCfg) {
        Copy-Item $exampleCfg (Join-Path $InstallDir "sdr-voter.example.toml") -Force
        if (-not (Test-Path $activeCfg)) {
            Copy-Item $exampleCfg $activeCfg
            Write-Log "Created default config: $activeCfg"
        } else {
            $hadExisting = $true
            Write-Log "Preserved existing config: $activeCfg"
        }
    }

    if ((Test-Path $activeCfg) -and -not $NonInteractive) {
        Invoke-InteractiveSetup $activeCfg $hadExisting
    }

    $uninstSrc = Join-Path $srcDir "uninstall.ps1"
    if (Test-Path $uninstSrc) {
        Copy-Item $uninstSrc (Join-Path $InstallDir "uninstall.ps1") -Force
        Write-Log "Installed uninstaller: $(Join-Path $InstallDir 'uninstall.ps1')"
    }

    if (-not $NoPath) {
        $userPath = [Environment]::GetEnvironmentVariable("Path", "User")
        $entries = @()
        if ($userPath) { $entries = $userPath -split ";" | Where-Object { $_ -ne "" } }
        if ($entries -notcontains $InstallDir) {
            $newPath = ($entries + $InstallDir) -join ";"
            [Environment]::SetEnvironmentVariable("Path", $newPath, "User")
            $env:Path = "$env:Path;$InstallDir"
            Write-Log "Added $InstallDir to user PATH (open a new terminal if needed)."
        }
    }

    Test-Dependencies $InstallDir
    Write-Log "Installation complete!"
    Write-Log "Launch Web Console: `"$(Join-Path $InstallDir 'sdr-voter.exe')`" --config `"$activeCfg`""
    Write-Log "Then open http://127.0.0.1:8080 to create your Admin login and search the built-in Repeater Directory."
    Write-Log "To uninstall cleanly: powershell -ExecutionPolicy Bypass -File `"$(Join-Path $InstallDir 'uninstall.ps1')`" -All"
}
finally {
    if ($tmpDir -and (Test-Path $tmpDir)) {
        Remove-Item -Path $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}
