param(
    [string]$Go = 'go',
    [string]$Version = ''
)

$ErrorActionPreference = 'Stop'
$originalGOOS, $originalGOARCH, $originalCGO = $env:GOOS, $env:GOARCH, $env:CGO_ENABLED
Push-Location -LiteralPath $PSScriptRoot
try {
    if ([string]::IsNullOrWhiteSpace($Version)) {
        if (-not [string]::IsNullOrWhiteSpace($env:RELEASE_TAG)) {
            $Version = $env:RELEASE_TAG
        } elseif (-not [string]::IsNullOrWhiteSpace($env:GITHUB_REF_NAME) -and $env:GITHUB_REF_NAME.StartsWith('v')) {
            $Version = $env:GITHUB_REF_NAME
        } else {
            $tag = & git describe --tags --exact-match 2>$null
            if ($LASTEXITCODE -eq 0 -and -not [string]::IsNullOrWhiteSpace($tag)) {
                $Version = $tag.Trim()
            } else {
                $desc = & git describe --tags --always --dirty 2>$null
                if ($LASTEXITCODE -eq 0 -and -not [string]::IsNullOrWhiteSpace($desc)) {
                    $Version = $desc.Trim()
                } else {
                    $Version = 'dev'
                }
            }
        }
    }
    $safeVersion = ($Version.Trim() -replace '[^A-Za-z0-9._+-]', '-')
    if ([string]::IsNullOrWhiteSpace($safeVersion)) {
        $safeVersion = 'dev'
    }
    $outputPath = "dist/MultiFRP-$safeVersion-windows-amd64.exe"

    New-Item -ItemType Directory -Force -Path dist | Out-Null
    & $Go run github.com/akavel/rsrc@v0.10.2 -arch amd64 -manifest cmd/client/client.manifest -o cmd/client/client_windows_amd64.syso
    if ($LASTEXITCODE -ne 0) { throw 'Generating the Windows manifest failed.' }
    $env:GOOS = 'windows'
    $env:GOARCH = 'amd64'
    $env:CGO_ENABLED = '0'
    & $Go build -trimpath -ldflags "-H windowsgui -s -w -X main.appVersion=$safeVersion" -o $outputPath ./cmd/client
    if ($LASTEXITCODE -ne 0) { throw 'Building the Windows client failed.' }
    Write-Output "Built $outputPath"
} finally {
    $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = $originalGOOS, $originalGOARCH, $originalCGO
    Pop-Location
}
