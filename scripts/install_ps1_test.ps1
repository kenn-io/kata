$ErrorActionPreference = 'Stop'

$script:InstallerPath = Join-Path $PSScriptRoot 'install.ps1'

function Fail($Message) {
    Write-Error "FAIL: $Message"
    exit 1
}

function Assert-Equal($Expected, $Actual, $Context) {
    if ($Expected -ne $Actual) {
        Fail "$Context expected [$Expected], got [$Actual]"
    }
}

function Assert-True($Condition, $Context) {
    if (-not $Condition) {
        Fail $Context
    }
}

function Assert-Throws($ExpectedMessage, [scriptblock]$Block, $Context) {
    try {
        & $Block
    } catch {
        if ($_.Exception.Message -notlike "*$ExpectedMessage*") {
            Fail "$Context expected error containing [$ExpectedMessage], got [$($_.Exception.Message)]"
        }
        return
    }
    Fail "$Context expected an error"
}

function Invoke-WebRequest {
    throw "installer unexpectedly ran while dot-sourced"
}

. $script:InstallerPath
$script:OriginalTestReleaseAsset = (Get-Command Test-ReleaseAsset).ScriptBlock

function Set-ReleaseAssetMock([scriptblock]$Mock) {
    Set-Item -Path function:script:Test-ReleaseAsset -Value $Mock
}

function Restore-ReleaseAssetMock {
    Set-Item -Path function:script:Test-ReleaseAsset -Value $script:OriginalTestReleaseAsset
}

function Test-DotSourceLoadsHelpersWithoutInstalling {
    Assert-True (Get-Command Resolve-ReleaseArch -ErrorAction SilentlyContinue) "Resolve-ReleaseArch should be loaded"
    Assert-True (Get-Command Verify-Checksum -ErrorAction SilentlyContinue) "Verify-Checksum should be loaded"
}

function Test-ResolveReleaseArchUsesDetectedWindowsArm64Asset {
    $script:ReleaseAssetUrls = @()
    Set-ReleaseAssetMock {
        param([string]$Url)
        $script:ReleaseAssetUrls += $Url
        return $true
    }

    try {
        $arch = Resolve-ReleaseArch -DetectedArch 'arm64' -Version 'v0.5.0'

        Assert-Equal 'arm64' $arch "arm64 asset selection"
        Assert-Equal 1 $script:ReleaseAssetUrls.Count "arm64 asset selection URL count"
        Assert-True ($script:ReleaseAssetUrls[0].EndsWith('/kata_0.5.0_windows_arm64.zip')) "arm64 asset selection URL"
    } finally {
        Restore-ReleaseAssetMock
    }
}

function Test-ResolveReleaseArchDoesNotFallbackFromArm64ToAmd64 {
    $script:ReleaseAssetUrls = @()
    Set-ReleaseAssetMock {
        param([string]$Url)
        $script:ReleaseAssetUrls += $Url
        return $false
    }

    try {
        $arch = Resolve-ReleaseArch -DetectedArch 'arm64' -Version 'v0.5.0'

        Assert-Equal $null $arch "missing arm64 asset selection"
        Assert-Equal 1 $script:ReleaseAssetUrls.Count "missing arm64 asset URL count"
        Assert-True ($script:ReleaseAssetUrls[0].EndsWith('/kata_0.5.0_windows_arm64.zip')) "missing arm64 asset URL"
    } finally {
        Restore-ReleaseAssetMock
    }
}

function Test-VerifyChecksumAcceptsMatchingHash {
    $tmp = Join-Path ([System.IO.Path]::GetTempPath()) "kata-install-ps1-test-$(Get-Random)"
    New-Item -ItemType Directory -Path $tmp -Force | Out-Null
    try {
        $archiveName = 'kata_0.5.0_windows_amd64.zip'
        $archivePath = Join-Path $tmp $archiveName
        $checksumFile = Join-Path $tmp 'SHA256SUMS'
        Set-Content -LiteralPath $archivePath -Value 'archive payload' -NoNewline
        $hash = (Get-FileHash -Path $archivePath -Algorithm SHA256).Hash.ToLower()
        Set-Content -LiteralPath $checksumFile -Value "$hash  *$archiveName"

        Verify-Checksum -ArchivePath $archivePath -ChecksumFile $checksumFile -ArchiveName $archiveName
    } finally {
        Remove-Item $tmp -Recurse -Force -ErrorAction SilentlyContinue
    }
}

function Test-VerifyChecksumRejectsMismatch {
    $tmp = Join-Path ([System.IO.Path]::GetTempPath()) "kata-install-ps1-test-$(Get-Random)"
    New-Item -ItemType Directory -Path $tmp -Force | Out-Null
    try {
        $archiveName = 'kata_0.5.0_windows_amd64.zip'
        $archivePath = Join-Path $tmp $archiveName
        $checksumFile = Join-Path $tmp 'SHA256SUMS'
        Set-Content -LiteralPath $archivePath -Value 'archive payload' -NoNewline
        Set-Content -LiteralPath $checksumFile -Value "0000000000000000000000000000000000000000000000000000000000000000  $archiveName"

        Assert-Throws 'Checksum verification failed' {
            Verify-Checksum -ArchivePath $archivePath -ChecksumFile $checksumFile -ArchiveName $archiveName
        } "checksum mismatch"
    } finally {
        Remove-Item $tmp -Recurse -Force -ErrorAction SilentlyContinue
    }
}

function Test-AssertReleaseBinaryRejectsMissingWebAssets {
    $tmp = Join-Path ([System.IO.Path]::GetTempPath()) "kata-install-ps1-web-test-$(Get-Random)"
    New-Item -ItemType Directory -Path $tmp -Force | Out-Null
    try {
        $fakeBinary = Join-Path $tmp 'invalid-release.ps1'
        Set-Content -LiteralPath $fakeBinary -Value "throw 'invalid binary'"

        Assert-Throws 'validated Kata web UI' {
            Assert-ReleaseBinary -BinaryPath $fakeBinary -Version 'v0.14.0'
        } "release web asset validation"
    } finally {
        Remove-Item $tmp -Recurse -Force -ErrorAction SilentlyContinue
    }
}

function Test-AssertReleaseBinaryAcceptsLegacyRelease {
    $tmp = Join-Path ([System.IO.Path]::GetTempPath()) "kata-install-ps1-legacy-test-$(Get-Random)"
    New-Item -ItemType Directory -Path $tmp -Force | Out-Null
    try {
        $fakeBinary = Join-Path $tmp 'legacy-release.ps1'
        Set-Content -LiteralPath $fakeBinary -Value "throw 'legacy binary has no web check'"

        Assert-ReleaseBinary -BinaryPath $fakeBinary -Version 'v0.13.0'
    } finally {
        Remove-Item $tmp -Recurse -Force -ErrorAction SilentlyContinue
    }
}

function Test-AssertReleaseBinaryRejectsNoncanonicalLegacyVersions {
    $tmp = Join-Path ([System.IO.Path]::GetTempPath()) "kata-install-ps1-version-test-$(Get-Random)"
    New-Item -ItemType Directory -Path $tmp -Force | Out-Null
    try {
        $fakeBinary = Join-Path $tmp 'invalid-release.ps1'
        Set-Content -LiteralPath $fakeBinary -Value "throw 'invalid binary'"

        foreach ($version in @('V0.13.0', "v0.13.0`n", 'v0.013.0', 'v0.13.0-rc.1', 'v1.0.0', '')) {
            Assert-Throws 'validated Kata web UI' {
                Assert-ReleaseBinary -BinaryPath $fakeBinary -Version $version
            } "noncanonical release version [$version]"
        }
    } finally {
        Remove-Item $tmp -Recurse -Force -ErrorAction SilentlyContinue
    }
}

function Test-DownloadSuppressesProgress {
    $ProgressPreference = 'Continue'
    function Invoke-WebRequest {
        Assert-Equal 'SilentlyContinue' $ProgressPreference 'download progress'
    }
    Invoke-WebRequestCompat -Uri 'https://example.com/archive.zip' -OutFile 'archive.zip'
    Assert-Equal 'Continue' $ProgressPreference 'caller progress'
}

function Test-HiddenInstallDirectory {
    $tmp = Join-Path ([IO.Path]::GetTempPath()) ".kata-install-$(Get-Random)"
    $dir = New-Item -ItemType Directory -Path $tmp
    try {
        $dir.Attributes = $dir.Attributes -bor [IO.FileAttributes]::Hidden
        Install-KataBinary $script:InstallerPath $tmp
        Assert-True ([IO.File]::Exists((Join-Path $tmp 'kata.exe'))) 'install in hidden directory'
    } finally {
        Remove-Item -LiteralPath $tmp -Recurse -Force
    }
}

function Test-UpgradeRestoresPreviousBinary {
    $tmp = Join-Path ([IO.Path]::GetTempPath()) "kata-install-$(Get-Random)"
    New-Item -ItemType Directory -Path $tmp | Out-Null
    $dest = Join-Path $tmp 'kata.exe'
    try {
        Set-Content -LiteralPath $dest -Value 'old'
        # Make the staged file disappear before the installer tries to move it.
        function Copy-Item($LiteralPath, $Destination) {
            Assert-True ([IO.Path]::GetFileName($Destination) -cmatch '^\.kata-[0-9a-f]{8}\z') 'short staged filename'
            Microsoft.PowerShell.Management\Copy-Item -LiteralPath $LiteralPath -Destination $Destination
            Remove-Item -LiteralPath $Destination -Force
        }
        Assert-Throws 'Could not replace' {
            Install-KataBinary $script:InstallerPath $tmp
        } 'missing staged binary'
        Assert-Equal 'old' (Get-Content -LiteralPath $dest) 'restored binary'
    } finally {
        Remove-Item -LiteralPath $tmp -Recurse -Force
    }
}

function Test-InstallCleansOnlyInstallerBackups {
    $tmp = Join-Path ([IO.Path]::GetTempPath()) "kata-install-$(Get-Random)"
    New-Item -ItemType Directory -Path $tmp | Out-Null
    try {
        $manual = Join-Path $tmp '.kata-manual.old'
        $backup = Join-Path $tmp '.kata-a1b2c3d4.old'
        Set-Content -LiteralPath $manual -Value 'saved'
        Set-Content -LiteralPath $backup -Value 'old'
        Install-KataBinary $script:InstallerPath $tmp
        Assert-True ([IO.File]::Exists($manual)) 'preserve manual backup'
        Assert-True (-not [IO.File]::Exists($backup)) 'remove installer backup'
    } finally {
        Remove-Item -LiteralPath $tmp -Recurse -Force
    }
}

function Test-UpgradeMappedBinary {
    $tmp = Join-Path ([IO.Path]::GetTempPath()) "kata-install-$(Get-Random)"
    New-Item -ItemType Directory -Path $tmp | Out-Null
    $source = Join-Path $tmp 'release.exe'
    $dest = Join-Path $tmp 'kata.exe'
    try {
        Set-Content -LiteralPath $source -Value 'old'
        Install-KataBinary $source $tmp
        Set-Content -LiteralPath $source -Value 'new'
        # Like a running executable, a mapped file on Windows can be renamed but not deleted.
        $stream = [IO.File]::Open($dest, 'Open', 'Read', 'Read, Delete')
        try {
            $mapping = [IO.MemoryMappedFiles.MemoryMappedFile]::CreateFromFile($stream, [NullString]::Value, 0, 'Read', 'None', $true)
        } finally {
            $stream.Dispose()
        }
        try {
            Install-KataBinary $source $tmp
            Assert-Equal 'new' (Get-Content -LiteralPath $dest) 'upgrade while mapped'
        } finally {
            $mapping.Dispose()
        }
        Install-KataBinary $source $tmp
        Assert-Equal 2 @(Get-ChildItem -LiteralPath $tmp -Force).Count 'cleanup after upgrade'
    } finally {
        Remove-Item -LiteralPath $tmp -Recurse -Force
    }
}

Test-DotSourceLoadsHelpersWithoutInstalling
Test-DownloadSuppressesProgress
Test-HiddenInstallDirectory
Test-UpgradeRestoresPreviousBinary
Test-InstallCleansOnlyInstallerBackups
Test-UpgradeMappedBinary
Test-ResolveReleaseArchUsesDetectedWindowsArm64Asset
Test-ResolveReleaseArchDoesNotFallbackFromArm64ToAmd64
Test-VerifyChecksumAcceptsMatchingHash
Test-VerifyChecksumRejectsMismatch
Test-AssertReleaseBinaryRejectsMissingWebAssets
Test-AssertReleaseBinaryAcceptsLegacyRelease
Test-AssertReleaseBinaryRejectsNoncanonicalLegacyVersions

Write-Host "PowerShell installer tests passed"
