# Clean uninstaller for sdr-voter on Windows.

[CmdletBinding()]
param(
    [string]$InstallDir = (Join-Path $env:LOCALAPPDATA "sdr-voter"),
    [switch]$Purge,
    [switch]$All,
    [switch]$DryRun
)

$ErrorActionPreference = "Stop"

function Write-Log([string]$Msg) {
    Write-Host "[sdr-voter-uninstall] $Msg"
}

$purgeAll = $Purge -or $All

# 1. Stop any running sdr-voter process
$procs = Get-Process -Name "sdr-voter" -ErrorAction SilentlyContinue
if ($procs) {
    if ($DryRun) {
        Write-Log "[dry-run] Would stop running sdr-voter process(es)"
    } else {
        $procs | Stop-Process -Force
        Write-Log "Stopped running sdr-voter process(es)."
    }
}

# 2. Remove InstallDir from user PATH
$userPath = [Environment]::GetEnvironmentVariable("Path", "User")
if ($userPath) {
    $entries = $userPath -split ";" | Where-Object { $_ -ne "" }
    $filtered = $entries | Where-Object { $_.TrimEnd("\") -ine $InstallDir.TrimEnd("\") }
    if ($filtered.Count -ne $entries.Count) {
        if ($DryRun) {
            Write-Log "[dry-run] Would remove $InstallDir from user PATH"
        } else {
            [Environment]::SetEnvironmentVariable("Path", ($filtered -join ";"), "User")
            Write-Log "Removed $InstallDir from user PATH."
        }
    }
}

# 3. Remove binaries and optionally configuration/directory
if (Test-Path $InstallDir) {
    if ($purgeAll) {
        if ($DryRun) {
            Write-Log "[dry-run] Would remove entire directory: $InstallDir"
        } else {
            Remove-Item -Path $InstallDir -Recurse -Force
            Write-Log "Removed directory: $InstallDir"
        }
    } else {
        foreach ($file in @("sdr-voter.exe", "sdr-voter.example.toml", "rtl_tcp.exe", "rtl_sdr.exe", "rtl_test.exe", "rtlsdr.dll", "pthreadVC2.dll", "msvcr100.dll", "THIRD_PARTY_NOTICES.txt")) {
            $target = Join-Path $InstallDir $file
            if (Test-Path $target) {
                if ($DryRun) {
                    Write-Log "[dry-run] Would remove: $target"
                } else {
                    Remove-Item -Path $target -Force
                    Write-Log "Removed: $target"
                }
            }
        }
        if (Test-Path (Join-Path $InstallDir "sdr-voter.toml")) {
            Write-Log "Kept configuration file: $(Join-Path $InstallDir 'sdr-voter.toml') (pass -All or -Purge to remove everything)"
        }
    }
} else {
    Write-Log "Install directory not found: $InstallDir"
}

Write-Log "Uninstall complete."
