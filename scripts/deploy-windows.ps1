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
$WindowsBin = Join-Path (Join-Path $RepoRoot "bin") "phototracker-windows-$Arch.exe"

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
$ToolsDir = Join-Path (Join-Path $DeployRoot "tools") "windows"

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
    '  for /f "usebackq tokens=1,* delims==" %%A in ("%~dp0.env.windows") do ('
    '    set "_PT_K=%%~A"'
    '    set "_PT_V=%%~B"'
    '    call :apply_env_override'
    '  )'
    '  for /f "delims==" %%V in (''set _PT_ENV_ 2^>nul'') do set "%%V="'
    '  set "_PT_K="'
    '  set "_PT_V="'
    '  set "_PT_KEY="'
    '  set "_PT_HEAD="'
    ')'
    ''
    'rem Expose optional local media tools (exiftool.exe, ffmpeg.exe, heif-convert.exe).'
    'rem Prepend generic tools\ first, then tools\windows\ so OS-specific binaries win.'
    'if exist "%~dp0tools" set "PATH=%~dp0tools;%PATH%"'
    'if exist "%~dp0tools\windows" set "PATH=%~dp0tools\windows;%PATH%"'
    ''
    'set "APP_PORT=%PORT%"'
    'if not defined APP_PORT if exist "%~dp0.env" ('
    '  for /f "usebackq tokens=1,* delims==" %%A in ("%~dp0.env") do ('
    '    set "_PT_K=%%~A"'
    '    set "_PT_V=%%~B"'
    '    call :read_port_override'
    '  )'
    '  set "_PT_K="'
    '  set "_PT_V="'
    '  set "_PT_KEY="'
    ')'
    'if defined APP_PORT for /f "tokens=1 delims=#''	 " %%P in ("%APP_PORT%") do set "APP_PORT=%%~P"'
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
    'if not defined NO_BROWSER start "" /b cmd /c "ping -n 2 127.0.0.1 >nul & start "" http://127.0.0.1:%APP_PORT%"'
    '"%~dp0app\phototracker.exe"'
    'set "_PT_EXIT=%ERRORLEVEL%"'
    'if not "%_PT_EXIT%"=="0" pause'
    'exit /b %_PT_EXIT%'
    ''
    ':apply_env_override'
    'set "_PT_KEY="'
    'set "_PT_HEAD="'
    'for /f "tokens=1,2,*" %%I in ("%_PT_K%") do if "%%I"=="export" (if "%%K"=="" set "_PT_KEY=%%J") else (if "%%J"=="" set "_PT_KEY=%%I")'
    'if not defined _PT_KEY exit /b 0'
    'if "%_PT_KEY:~0,1%"=="#" exit /b 0'
    'set _PT_KEY| findstr /r "^_PT_KEY=[A-Za-z_][A-Za-z0-9_]*$" >nul || exit /b 0'
    ':trim_v_lead'
    'if not defined _PT_V goto :apply_env_set'
    'if "%_PT_V:~0,1%"==" " ('
    '  set "_PT_V=%_PT_V:~1%"'
    '  goto :trim_v_lead'
    ')'
    'if not "%_PT_V%"=="''" if "%_PT_V:~0,1%"=="''" if "%_PT_V:~-1%"=="''" ('
    '  set "_PT_V=%_PT_V:~1,-1%"'
    '  goto :apply_env_set'
    ')'
    'if "%_PT_V: #=%"=="%_PT_V%" goto :apply_env_set'
    'for /f "tokens=1 delims=#" %%X in ("%_PT_V%") do set "_PT_HEAD=%%X"'
    'if not defined _PT_HEAD goto :apply_env_set'
    'if "%_PT_HEAD:~-1%"==" " set "_PT_V=%_PT_HEAD:~0,-1%"'
    ':apply_env_set'
    'if defined %_PT_KEY% if not defined _PT_ENV_%_PT_KEY% exit /b 0'
    'set "%_PT_KEY%=%_PT_V%"'
    'set "_PT_ENV_%_PT_KEY%=1"'
    'exit /b 0'
    ''
    ':read_port_override'
    'set "_PT_KEY="'
    'for /f "tokens=1,2,*" %%I in ("%_PT_K%") do if "%%I"=="export" (if "%%K"=="" set "_PT_KEY=%%J") else (if "%%J"=="" set "_PT_KEY=%%I")'
    'if not "%_PT_KEY%"=="PORT" exit /b 0'
    'if defined _PT_V for /f "tokens=1 delims=#''	 " %%P in ("%_PT_V%") do set "APP_PORT=%%~P"'
    'exit /b 0'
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
