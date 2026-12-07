param(
    [Parameter(Mandatory = $true, Position = 0)]
    [string]$DeployDir,

    [Parameter(Position = 1)]
    [string]$Arch = "amd64",

    [switch]$Build
)

$ErrorActionPreference = "Stop"

if ([string]::IsNullOrWhiteSpace($DeployDir)) {
    Write-Error "DeployDir cannot be empty."
    exit 1
}

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).ProviderPath
$WindowsBin = Join-Path $RepoRoot "bin\phototracker-windows-$Arch.exe"

if ($Build) {
    $WebDir = Join-Path $RepoRoot "web"
    & npm --prefix $WebDir run build
    if ($LASTEXITCODE -ne 0) {
        exit $LASTEXITCODE
    }

    $PrevCgo = $env:CGO_ENABLED
    $PrevGoos = $env:GOOS
    $PrevGoarch = $env:GOARCH
    Push-Location $RepoRoot
    try {
        $env:CGO_ENABLED = "0"
        $env:GOOS = "windows"
        $env:GOARCH = $Arch
        & go build -o $WindowsBin ./cmd/phototracker
        if ($LASTEXITCODE -ne 0) {
            exit $LASTEXITCODE
        }
    }
    finally {
        Pop-Location
        if ($null -eq $PrevCgo) { Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue } else { $env:CGO_ENABLED = $PrevCgo }
        if ($null -eq $PrevGoos) { Remove-Item Env:GOOS -ErrorAction SilentlyContinue } else { $env:GOOS = $PrevGoos }
        if ($null -eq $PrevGoarch) { Remove-Item Env:GOARCH -ErrorAction SilentlyContinue } else { $env:GOARCH = $PrevGoarch }
    }
}

if (-not (Test-Path -LiteralPath $WindowsBin -PathType Leaf)) {
    Write-Error "Expected Windows binary not found: $WindowsBin`nRun with -Build or run 'make build-windows ARCH=$Arch' first."
    exit 1
}

$null = New-Item -ItemType Directory -Force -Path $DeployDir
$DeployRoot = (Resolve-Path -LiteralPath $DeployDir).ProviderPath

$AppDir = Join-Path $DeployRoot "app"
$DataDir = Join-Path $DeployRoot "data"
$ToolsDir = Join-Path $DeployRoot "tools\windows"

$null = New-Item -ItemType Directory -Force -Path $AppDir, $DataDir, $ToolsDir

Copy-Item -LiteralPath $WindowsBin -Destination (Join-Path $AppDir "phototracker.exe") -Force

$Utf8NoBom = [System.Text.UTF8Encoding]::new($false)

$StartBatLines = @(
    '@echo off'
    'setlocal EnableExtensions'
    'cd /d "%~dp0"'
    'chcp 65001 >nul'
    ''
    'rem Load optional Windows-specific overrides without clobbering process env vars.'
    'if exist "%~dp0.env.windows" ('
    '  for /f "usebackq eol=# tokens=1,* delims==" %%A in ("%~dp0.env.windows") do ('
    '    if not "%%~A"=="" if not defined %%~A set "%%~A=%%~B"'
    '  )'
    ')'
    ''
    'rem Expose optional local media tools (exiftool.exe, ffmpeg.exe, heif-convert.exe).'
    'if exist "%~dp0tools\windows" set "PATH=%~dp0tools\windows;%PATH%"'
    'if exist "%~dp0tools" set "PATH=%~dp0tools;%PATH%"'
    ''
    'set "APP_PORT=%PORT%"'
    'if not defined APP_PORT if exist "%~dp0.env" ('
    '  for /f "usebackq eol=# tokens=1,* delims==" %%A in ("%~dp0.env") do ('
    '    if /i "%%~A"=="PORT" if not "%%~B"=="" set "APP_PORT=%%~B"'
    '  )'
    ')'
    'if not defined APP_PORT set "APP_PORT=8080"'
    ''
    'if not exist "%~dp0app\phototracker.exe" ('
    '  echo Error: "%~dp0app\phototracker.exe" not found.'
    '  pause'
    '  exit /b 1'
    ')'
    ''
    'echo Starting Photo View Tracker at http://127.0.0.1:%APP_PORT%'
    'echo Press Ctrl+C to stop cleanly ^(checkpoints SQLite WAL^).'
    'if not defined NO_BROWSER start "" "http://127.0.0.1:%APP_PORT%"'
    '"%~dp0app\phototracker.exe"'
    'if errorlevel 1 pause'
)
[System.IO.File]::WriteAllText((Join-Path $DeployRoot "start.bat"), ($StartBatLines -join "`r`n") + "`r`n", $Utf8NoBom)

$DotEnvPath = Join-Path $DeployRoot ".env"
if (-not (Test-Path -LiteralPath $DotEnvPath)) {
    $DotEnvLines = @(
        '# Photo View Tracker Portable Configuration'
        '# Shared by Windows (start.bat) and Linux (start.sh).'
        '# To override OS-specific absolute photo paths, create .env.windows or .env.linux'
        '# next to this file (for example: LIBRARY_PATH=X:\MyPhotos or LIBRARY_PATH=/mnt/x/MyPhotos).'
        ''
        'LIBRARY_PATH=./library'
        'DB_PATH=./data/photos.db'
        'CACHE_PATH=./data/cache'
        ''
        'HOST=127.0.0.1'
        'PORT=8080'
        'AUTH_DISABLED=true'
        ''
        'LOG_FORMAT=text'
        'LOG_LEVEL=info'
    )
    [System.IO.File]::WriteAllText($DotEnvPath, ($DotEnvLines -join "`r`n") + "`r`n", $Utf8NoBom)
}

Write-Output "Deployed Windows bundle to: $DeployRoot"
