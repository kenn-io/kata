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
$originalPath = $env:Path
try {
    # Let where.exe find the staged program's --help argument for both releases.
    New-Item -ItemType Directory -Path $env:KATA_INSTALL_DIR | Out-Null
    New-Item -ItemType File -Path (Join-Path $env:KATA_INSTALL_DIR "--help.exe") | Out-Null
    $env:Path = "$env:KATA_INSTALL_DIR;$originalPath"
    $release.program = "$env:SystemRoot\System32\where.exe"
    $release.tag = 'v0.13.0'
    & "$PSScriptRoot/install.ps1"
    $dest = Join-Path $env:KATA_INSTALL_DIR 'kata.exe'
    if (-not [IO.File]::Exists($dest)) { throw 'Legacy release was not installed' }
    Set-Content -LiteralPath $dest -Value 'previous'
    foreach ($tag in @('v0.14.0', 'v1.0.0')) {
        $release.tag = $tag
        try {
            & "$PSScriptRoot/install.ps1"
            throw "Accepted invalid release $tag"
        } catch {
            if ($_.Exception.Message -notlike '*cannot run on this computer or is missing its web UI*') { throw }
        }
        if ((Get-Content -LiteralPath $dest) -ne 'previous') { throw 'Replaced working program' }
    }

    $release.tag = 'v0.14.0'
    Push-Location $env:KATA_INSTALL_DIR
    try {
        # where.exe succeeds when it finds the argument in the current directory.
        New-Item -ItemType File -Path '_web-assets-check.exe' | Out-Null
        & "$PSScriptRoot/install.ps1"
        if ((Get-FileHash $dest).Hash -ne (Get-FileHash $release.program).Hash) { throw 'Current release was not installed' }
    } finally { Pop-Location }
} finally {
    $env:Path = $originalPath
    Remove-Item -LiteralPath $env:KATA_INSTALL_DIR -Recurse -Force -ErrorAction SilentlyContinue
}
