#!/usr/bin/env pwsh
#Requires -Version 7

# Set build flags
$env:GOARCH = "amd64" # Use 64-bit as default architecture
$versionFlag = "-X github.com/RewstApp/agent-smith-go/internal/version.Version=v$(cz version -p)"

if ($IsWindows) {
    # Set build output 
    $buildOutput = "./dist/rewst_agent_config.win.exe"

    # Build the executables for windows
    $env:GOOS = "windows"
    go build -ldflags="-w -s $versionFlag" -o $buildOutput "./cmd/agent_smith"

    # Create a build winres.json for patch
    # winres takes a four-part numeric version: a pre-release tag
    # ("1.8.0-beta.0", sc-129692) contributes its MAJOR.MINOR.PATCH here and
    # keeps its full form in the -X version stamp above.
    $winVersion = ("$(cz version -p)" -split '[-+]')[0] + ".0"
    $winresObj = Get-Content -Path "./winres/winres.json" | Out-String | ConvertFrom-Json
    $winresObj."RT_MANIFEST"."#1"."0409"."identity"."version" = $winVersion
    $winresObj."RT_VERSION"."#1"."0000"."fixed"."file_version" = $winVersion
    $winresObj."RT_VERSION"."#1"."0000"."fixed"."product_version" = $winVersion
    $winresObj | ConvertTo-Json -Depth 16 -Compress | Out-File -FilePath "./dist/winres.json" -Encoding ASCII

    # Copy the icon
    Copy-Item "./winres/logo-rewsty.ico" "./dist/logo-rewsty.ico"

    # Patch the executable with go-winres, the version go.mod's tool block
    # pins (sc-143990; it was `go install ...@latest` before)
    go tool go-winres patch --no-backup --in "./dist/winres.json" $buildOutput

    Write-Output $buildOutput
}

if ($IsLinux) {
    # Set build output 
    $buildOutput = "./dist/rewst_agent_config.linux.bin"
    
    # Build the executables for linux
    $env:GOOS = "linux"
    go build -ldflags="-w -s $versionFlag" -o $buildOutput "./cmd/agent_smith"

    Write-Output $buildOutput
}

if ($IsMacOS) {
    # Set build output
    $buildOutput = "./dist/rewst_agent_config.mac-os.bin"

    # Build the executables for Mac OS
    $env:GOOS = "darwin"
    go build -ldflags="-w -s $versionFlag" -o $buildOutput "./cmd/agent_smith"

    Write-Output $buildOutput
}