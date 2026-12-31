@echo off
setlocal
cd /d "%~dp0"

rem Build a development/test EXE with NO embedded manifest (Windows default
rem asInvoker). Launched from a normal terminal it stays at Medium integrity,
rem so the developer/agent can stop, restart and overwrite it without UAC.
rem The shipped EXE (build.bat) keeps the requireAdministrator manifest.
rem The output is a temporary test artifact: delete it after testing and do
rem not keep it in the version folder, backups, Git, or a Release.

set "ROOT=%~dp0"
set "SRC=%ROOT%src"
set "EXE=%ROOT%exe\YehOpenCodeVoice-dev.exe"

set "GO="
for /f "delims=" %%G in ('where go 2^>nul') do if not defined GO set "GO=%%G"
if not defined GO if exist "%ProgramFiles%\Go\bin\go.exe" set "GO=%ProgramFiles%\Go\bin\go.exe"
if not defined GO if exist "%ProgramFiles(x86)%\Go\bin\go.exe" set "GO=%ProgramFiles(x86)%\Go\bin\go.exe"
if not defined GO if exist "%LOCALAPPDATA%\Programs\Go\bin\go.exe" set "GO=%LOCALAPPDATA%\Programs\Go\bin\go.exe"
if not defined GO (
    echo ERROR: Go toolchain not found. Install Go 1.27.3 or newer and rerun.
    exit /b 1
)

rem Recover from an interrupted previous run.
if exist "%SRC%\rsrc.syso.prod" if not exist "%SRC%\rsrc.syso" move /y "%SRC%\rsrc.syso.prod" "%SRC%\rsrc.syso" >nul

set "RENAMED="
if exist "%SRC%\rsrc.syso" (
    move /y "%SRC%\rsrc.syso" "%SRC%\rsrc.syso.prod" >nul
    if errorlevel 1 (
        echo ERROR: cannot temporarily move rsrc.syso.
        exit /b 1
    )
    set "RENAMED=1"
)

pushd "%SRC%"
"%GO%" build -mod=vendor -trimpath -ldflags="-H=windowsgui -s -w" -o "%EXE%" .
set "RC=%ERRORLEVEL%"
popd

if defined RENAMED move /y "%SRC%\rsrc.syso.prod" "%SRC%\rsrc.syso" >nul
if not "%RC%"=="0" (
    echo ERROR: dev build failed.
    exit /b %RC%
)

for %%F in ("%EXE%") do echo Built dev EXE: %%~nxF - %%~zF bytes
endlocal
exit /b 0
