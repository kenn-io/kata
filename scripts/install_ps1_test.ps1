$ErrorActionPreference = 'Stop'
$env:KATA_INSTALL_DIR = Join-Path ([IO.Path]::GetTempPath()) ".kata-install-$(Get-Random)"
$env:KATA_NO_MODIFY_PATH = '1'

$release = @{}
# Serve a valid archive with a stand-in for the web UI check.
function Invoke-WebRequest($Uri, $Method, $OutFile) {
    if ($Method -eq 'Head') {
        return @{ BaseResponse = @{ ResponseUri = [uri]"https://github.com/kenn-io/kata/releases/tag/$($release.tag)" } }
    }
    if ($Uri.EndsWith('/SHA256SUMS')) {
        Set-Content -LiteralPath $OutFile -Value $release.checksum -Encoding ascii
        return
    }
    $zip = [IO.Compression.ZipFile]::Open($OutFile, 'Create')
    try {
        $null = [IO.Compression.ZipFileExtensions]::CreateEntryFromFile($zip, $release.program, 'kata.exe')
    } finally { $zip.Dispose() }
    $release.checksum = "$((Get-FileHash $OutFile).Hash)  $([IO.Path]::GetFileName($OutFile))"
}

Add-Type -AssemblyName System.IO.Compression.FileSystem
try {
    $release.program = if ($IsLinux) { '/bin/false' } else { "$env:SystemRoot\System32\where.exe" }
    $release.tag = 'v0.13.0'
    & "$PSScriptRoot/install.ps1"
    $dest = Join-Path $env:KATA_INSTALL_DIR 'kata.exe'
    if (-not [IO.File]::Exists($dest)) { throw 'Legacy release was not installed' }
    Set-Content -LiteralPath $dest -Value 'previous'
    foreach ($tag in @('v0.14.0', 'V0.13.0', 'v0.013.0', 'v0.13.0-rc.1', 'v1.0.0')) {
        $release.tag = $tag
        try {
            & "$PSScriptRoot/install.ps1"
            throw "Accepted invalid release $tag"
        } catch {
            if ($_.Exception.Message -notlike '*validated Kata web UI*') { throw }
        }
        if ((Get-Content -LiteralPath $dest) -ne 'previous') { throw 'Replaced working program' }
    }

    $release.tag = 'v0.14.0'
    Push-Location $env:KATA_INSTALL_DIR
    try {
        # where.exe succeeds when it finds the argument in the current directory.
        if ($IsLinux) { $release.program = '/bin/true' }
        else { New-Item -ItemType File -Path '_web-assets-check.exe' | Out-Null }
        & "$PSScriptRoot/install.ps1"
        if ((Get-FileHash $dest).Hash -ne (Get-FileHash $release.program).Hash) { throw 'Current release was not installed' }
    } finally { Pop-Location }
} finally {
    Remove-Item -LiteralPath $env:KATA_INSTALL_DIR -Recurse -Force -ErrorAction SilentlyContinue
}
