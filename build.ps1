# Builds openmagic: tests, the two programs, openmagic-<version>.msi and
# openmagic-setup-<version>.exe (usbip-win2 + the MSI) into .\dist.
#
#   .\build.ps1 -Version 1.2.3
#
# Needs Go, the .NET SDK and WiX Toolset 6 (dotnet tool install --global wix) with the
# WixToolset.Util and WixToolset.BootstrapperApplications extensions.
param(
    # No default: an accidental low version would be refused as a downgrade.
    [Parameter(Mandatory)][ValidatePattern('^\d+\.\d+\.\d+$')][string]$Version,
    [string]$UsbipVersion = "0.9.8.1",
    [string]$UsbipSha256 = "38CAD6D4432B52D5BB9409D9AD03B72FDFFC4ADA4CD3A48FBECA1A2752A8518A"
)
$ErrorActionPreference = "Stop"
$root = $PSScriptRoot
$dist = Join-Path $root "dist"
New-Item -ItemType Directory -Force $dist | Out-Null

function Run($exe, [string[]]$argv) {
    & $exe @argv
    if ($LASTEXITCODE -ne 0) { throw "$exe failed ($LASTEXITCODE)" }
}

Push-Location $root
try {
    Run go @("vet", "./...")
    Run go @("test", "./...")
    $ld = "-s -w -X main.version=$Version"
    Run go @("build", "-trimpath", "-ldflags", $ld, "-o", "$dist\openmagic.exe", "./cmd/openmagic")
    Run go @("build", "-trimpath", "-ldflags", "$ld -H=windowsgui", "-o", "$dist\openmagic-tray.exe", "./cmd/openmagic-tray")

    # usbip-win2 installer for the bundle, checked against its known hash.
    $usbipName = "USBip-$UsbipVersion-x64.exe"
    $usbipDir = Join-Path $root "installer\usbip"
    $usbip = Join-Path $usbipDir $usbipName
    if (-not (Test-Path $usbip)) {
        New-Item -ItemType Directory -Force $usbipDir | Out-Null
        $url = "https://github.com/vadimgrn/usbip-win2/releases/download/v.$UsbipVersion/$usbipName"
        Write-Host "Downloading $url"
        Invoke-WebRequest $url -OutFile $usbip
    }
    if ((Get-FileHash $usbip -Algorithm SHA256).Hash -ne $UsbipSha256) { throw "${usbipName}: unexpected SHA-256" }

    Push-Location (Join-Path $root "installer")
    try {
        $msi = "$dist\openmagic-$Version.msi"
        Run wix @("build", "openmagic.wxs", "-arch", "x64", "-ext", "WixToolset.Util.wixext",
                  "-d", "Version=$Version", "-d", "Dist=$dist", "-o", $msi)
        Run wix @("build", "bundle.wxs", "-arch", "x64",
                  "-ext", "WixToolset.Util.wixext", "-ext", "WixToolset.BootstrapperApplications.wixext",
                  "-d", "Version=$Version", "-d", "Dist=$dist", "-d", "Vendor=$usbipDir", "-d", "UsbipInstaller=$usbipName", "-d", "UsbipVersion=$UsbipVersion",
                  "-o", "$dist\openmagic-setup-$Version.exe")
    } finally { Pop-Location }
    Remove-Item "$dist\*.wixpdb" -ErrorAction SilentlyContinue
    # Checksums of what a release publishes.
    Get-ChildItem $dist -Include "openmagic-$Version.msi", "openmagic-setup-$Version.exe" -Recurse |
        ForEach-Object { "{0}  {1}" -f (Get-FileHash $_.FullName -Algorithm SHA256).Hash.ToLower(), $_.Name } |
        Set-Content "$dist\SHA256SUMS.txt" -Encoding ascii
    Get-ChildItem $dist | Format-Table Name, Length
} finally { Pop-Location }
