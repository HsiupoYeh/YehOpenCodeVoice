@echo off
setlocal enabledelayedexpansion
cd /d "%~dp0"

set "ROOT=%~dp0"
set "SRC=%ROOT%src"
set "ICON=%ROOT%icon\YehOpenCodeVoice.ico"
set "EXE=%ROOT%exe\YehOpenCodeVoice.exe"
set "NSI=%ROOT%installer\YehOpenCodeVoice.nsi"

rem --- Locate the Go toolchain (do not rely on PATH) ---
set "GO="
for /f "delims=" %%G in ('where go 2^>nul') do if not defined GO set "GO=%%G"
if not defined GO if exist "%ProgramFiles%\Go\bin\go.exe" set "GO=%ProgramFiles%\Go\bin\go.exe"
if not defined GO if exist "%ProgramFiles(x86)%\Go\bin\go.exe" set "GO=%ProgramFiles(x86)%\Go\bin\go.exe"
if not defined GO if exist "%LOCALAPPDATA%\Programs\Go\bin\go.exe" set "GO=%LOCALAPPDATA%\Programs\Go\bin\go.exe"
if not defined GO (
    echo ERROR: Go toolchain not found. Install Go 1.27.3 or newer and rerun.
    exit /b 1
)

rem --- Locate rsrc.exe; install it with Go when missing ---
set "GOPATH="
for /f "delims=" %%G in ('""%GO%" env GOPATH" 2^>nul') do if not defined GOPATH set "GOPATH=%%G"
if not defined GOPATH set "GOPATH=%USERPROFILE%\go"
set "GOBIN="
for /f "delims=" %%G in ('""%GO%" env GOBIN" 2^>nul') do if not defined GOBIN set "GOBIN=%%G"
if not defined GOBIN set "GOBIN=%GOPATH%\bin"

set "RSRC="
if exist "%GOBIN%\rsrc.exe" set "RSRC=%GOBIN%\rsrc.exe"
if not defined RSRC if exist "%USERPROFILE%\go\bin\rsrc.exe" set "RSRC=%USERPROFILE%\go\bin\rsrc.exe"
if not defined RSRC (
    echo rsrc.exe not found - installing github.com/akavel/rsrc@v0.10.2 ...
    "%GO%" install github.com/akavel/rsrc@v0.10.2
    if errorlevel 1 (
        echo ERROR: go install rsrc failed.
        exit /b 1
    )
    if exist "%GOBIN%\rsrc.exe" set "RSRC=%GOBIN%\rsrc.exe"
)
if not defined RSRC if exist "%USERPROFILE%\go\bin\rsrc.exe" set "RSRC=%USERPROFILE%\go\bin\rsrc.exe"
if not defined RSRC (
    echo ERROR: rsrc.exe could not be located after installation.
    exit /b 1
)

rem --- Locate makensis.exe (skip installer build when absent) ---
set "MAKENSIS="
if exist "%ProgramFiles(x86)%\NSIS\makensis.exe" set "MAKENSIS=%ProgramFiles(x86)%\NSIS\makensis.exe"
if not defined MAKENSIS if exist "%ProgramFiles%\NSIS\makensis.exe" set "MAKENSIS=%ProgramFiles%\NSIS\makensis.exe"
if not defined MAKENSIS if exist "%LOCALAPPDATA%\Programs\NSIS\makensis.exe" set "MAKENSIS=%LOCALAPPDATA%\Programs\NSIS\makensis.exe"
if not defined MAKENSIS for /f "delims=" %%G in ('where makensis 2^>nul') do if not defined MAKENSIS set "MAKENSIS=%%G"

echo Using Go:      %GO%
echo Using rsrc:    %RSRC%
if defined MAKENSIS (echo Using NSIS:    !MAKENSIS!) else (echo Using NSIS:    not found - installer will be skipped)

rem --- [1/7] Verify the WASM voice model bundle is present and complete ---
rem Builds never download models. Check every file listed in bundleExpected
rem in src\models.go; report each missing, invalid or undersized file and fail.
set "MODEL_DIR=%ROOT%models\sherpa"
set "MODELS_OK=1"
call :check_model "sherpa-onnx-online-stream.js" 2000
call :check_model "sherpa-onnx-asr.js" 50000
call :check_model "sherpa-onnx-vad.js" 10000
call :check_model "sherpa-onnx-wasm-main-vad-asr.js" 80000
call :check_model "sherpa-onnx-wasm-main-vad-asr.wasm" 14000000
call :check_model "sherpa-onnx-wasm-main-vad-asr.data" 230000000
if "%MODELS_OK%"=="0" (
    echo ERROR: WASM models missing or below minimum size. See the list above.
    echo        build.bat does not download models. Recover manually with:
    echo          exe\YehOpenCodeVoice.exe --download-models
    echo        or from src: go run . --download-models
    exit /b 1
)
echo [1/7] WASM models present in models\sherpa

echo [2/7] Generating rsrc.syso (icon + manifest)...
pushd "%SRC%"
"%RSRC%" -ico "%ICON%" -manifest main.manifest -o rsrc.syso
if errorlevel 1 (
    echo ERROR: rsrc failed.
    popd
    exit /b 1
)

echo [3/7] Running unit tests...
"%GO%" test ./internal/...
if errorlevel 1 (
    echo ERROR: go test failed.
    popd
    exit /b 1
)

echo [4/7] Tidying module metadata and vendoring dependencies for offline builds...
"%GO%" mod tidy
if errorlevel 1 (
    echo ERROR: go mod tidy failed.
    popd
    exit /b 1
)
"%GO%" mod vendor
if errorlevel 1 (
    echo ERROR: go mod vendor failed.
    popd
    exit /b 1
)

echo [5/7] Building single-file GUI executable...
if not exist "%ROOT%exe" mkdir "%ROOT%exe"
"%GO%" build -mod=vendor -trimpath -ldflags="-H=windowsgui -s -w" -o "%EXE%" .
if errorlevel 1 (
    echo ERROR: go build failed.
    popd
    exit /b 1
)
popd

for %%F in ("%EXE%") do echo   Built: %%~nxF - %%~zF bytes

if defined MAKENSIS (
    echo [6/7] Building branded NSIS installer - bundles models\sherpa, can take a few minutes...
    "!MAKENSIS!" /V2 "%NSI%"
    if errorlevel 1 (
        echo ERROR: makensis failed.
        exit /b 1
    )
    for %%F in ("%ROOT%exe\YehOpenCodeVoice-Setup-v20270101a.exe") do echo   Built: %%~nxF - %%~zF bytes
) else (
    echo [6/7] makensis.exe not found - skipped installer. Install NSIS 3.13 and rerun.
    echo       Expected under Program Files or Program Files x86 in the NSIS folder.
)
echo [7/7] Done.
endlocal
exit /b 0

:check_model
set "MF=%MODEL_DIR%\%~1"
set "MIN=%~2"
if not exist "%MF%" (
    echo   MISSING: %~1 - need at least %MIN% bytes
    set "MODELS_OK=0"
    exit /b 0
)
set "ATTR="
set "SZ="
for %%S in ("%MF%") do (
    set "ATTR=%%~aS"
    set "SZ=%%~zS"
)
if /i "!ATTR:~0,1!"=="d" (
    echo   INVALID: %~1 is a directory, not a file
    set "MODELS_OK=0"
    exit /b 0
)
if not defined SZ (
    echo   INVALID: %~1 size could not be read
    set "MODELS_OK=0"
    exit /b 0
)
if !SZ! LSS %MIN% (
    echo   TOO SMALL: %~1 - !SZ! bytes - need at least %MIN% bytes
    set "MODELS_OK=0"
    exit /b 0
)
echo   OK: %~1 - !SZ! bytes
exit /b 0
