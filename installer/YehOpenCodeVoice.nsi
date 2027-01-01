; YehOpenCodeVoice NSIS installer
; Tool used to build this installer: NSIS 3.13 (makensis)
; License: zlib/libpng (free for commercial use)
;
; The installer UI deliberately uses only native NSIS / nsDialogs controls and
; text. No bitmap images are drawn on any page, so everything stays crisp at
; every Windows DPI scaling level.
;
; The installation directory is fixed to C:\YehOpenCodeVoice and must be
; completely empty. Any existing installation, service, running program, data
; or unrelated file blocks installation until it has been removed.
;
; Bundled payload: YehOpenCodeVoice.exe, HOWTO.html, licenses\THIRD-PARTY-NOTICES.txt,
; the four fixed default verification-page ad images under ads\ (ad-320x180.png,
; ad-480x270.png, ad-640x360.png, ad-960x540.png) and the official sherpa-onnx
; v2.0.4 WASM voice model bundle (SenseVoice int8 + Silero VAD) under models\sherpa.
; Users replace the ad images by overwriting the same-named PNG files; uninstall
; removes the whole ads\ folder including replaced images. The phone downloads that bundle once from
; the installed gateway and keeps it in Cache Storage, so the PC copy is what
; makes the gateway self-contained and offline-reinstallable. Third-party
; licenses and notices are installed alongside the program.

Unicode true
RequestExecutionLevel admin
ManifestDPIAware true

!include "MUI2.nsh"
!include "nsDialogs.nsh"
!include "LogicLib.nsh"
!include "StrFunc.nsh"

${Using:StrFunc} StrStr

!define APP_NAME "YehOpenCodeVoice"
!define COMPANY "HsiupoYeh"
!define VERSION "v20270101a"
!define INSTALL_DIR "C:\YehOpenCodeVoice"
!define UNINSTKEY "Software\Microsoft\Windows\CurrentVersion\Uninstall\YehOpenCodeVoice"
!define UNINSTALLER "$INSTDIR\Uninstall.exe"

Name "${APP_NAME} ${VERSION}"
Caption "${APP_NAME} 安裝程式 ${VERSION}"
BrandingText "${APP_NAME} ${VERSION}  •  ${COMPANY}"
OutFile "..\exe\YehOpenCodeVoice-Setup-${VERSION}.exe"
InstallDir "${INSTALL_DIR}"
ShowInstDetails nevershow
ShowUninstDetails nevershow
SetCompressor /SOLID lzma
SetCompressorDictSize 64

VIProductVersion "2027.01.01.1"
VIAddVersionKey "ProductName" "${APP_NAME}"
VIAddVersionKey "CompanyName" "${COMPANY}"
VIAddVersionKey "FileDescription" "${APP_NAME} Setup"
VIAddVersionKey "FileVersion" "${VERSION}"
VIAddVersionKey "ProductVersion" "${VERSION}"
VIAddVersionKey "LegalCopyright" "Copyright (C) ${COMPANY}"

; ---- Icons (multi-resolution .ico resources; Windows picks the right frame for the current DPI) ----
!define MUI_ICON "assets\setup.ico"
!define MUI_UNICON "assets\uninstall.ico"
!define MUI_ABORTWARNING

; ---- Pages: one install options page (fixed empty location + desktop shortcut), no images ----
Page custom InstallPageCreate InstallPageLeave
!insertmacro MUI_PAGE_INSTFILES
Page custom FinishPageCreate

!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
UninstPage custom un.UnFinishPageCreate

!insertmacro MUI_LANGUAGE "TradChinese"

Var DesktopCheck
Var DesktopEnable
Var InstallDirEdit
Var BlockReason

Function .onInit
    StrCpy $DesktopEnable "1"
    StrCpy $INSTDIR "${INSTALL_DIR}"
    StrCpy $BlockReason ""

    ; 1) The fixed target directory must be absent or completely empty.
    ;    NSIS may report "." and ".." for an existing empty folder.
    FindFirst $0 $1 "$INSTDIR\*"
    dir_scan_loop:
        StrCmp $1 "" dir_scan_done
        StrCmp $1 "." dir_scan_next
        StrCmp $1 ".." dir_scan_next
        StrCpy $BlockReason "folder"
        Goto dir_scan_done
    dir_scan_next:
        FindNext $0 $1
        Goto dir_scan_loop
    dir_scan_done:
        FindClose $0

    ; 2) No previous installation may still be registered, even if its files
    ;    were installed somewhere else by an older version.
    ${If} $BlockReason == ""
        ReadRegStr $2 HKLM "${UNINSTKEY}" "InstallLocation"
        ReadRegStr $3 HKLM "${UNINSTKEY}" "UninstallString"
        ${If} $2 != ""
        ${OrIf} $3 != ""
            StrCpy $BlockReason "registry"
        ${EndIf}
    ${EndIf}

    ; 3) No existing Windows service with the fixed service name.
    ${If} $BlockReason == ""
        nsExec::Exec '"$SYSDIR\sc.exe" query YehOpenCodeVoice'
        Pop $0
        ${If} $0 == 0
            StrCpy $BlockReason "service"
        ${EndIf}
    ${EndIf}

    ; 4) No running main program (from any location).
    ${If} $BlockReason == ""
        nsExec::ExecToStack '"$SYSDIR\tasklist.exe" /FI "IMAGENAME eq YehOpenCodeVoice.exe" /NH'
        Pop $0
        Pop $2
        ${StrStr} $3 $2 "YehOpenCodeVoice.exe"
        ${If} $3 != ""
            StrCpy $BlockReason "process"
        ${EndIf}
    ${EndIf}

    ${If} $BlockReason != ""
        StrCmp $BlockReason "folder" 0 +2
            StrCpy $4 "目標資料夾 $INSTDIR 內已有檔案或資料夾。$\r$\n$\r$\n安裝前必須先解除安裝舊版並清空這個資料夾；安裝程式不會覆蓋、保留或移除既有內容。"
        StrCmp $BlockReason "registry" 0 +2
            StrCpy $4 "系統中仍有舊版 ${APP_NAME} 的安裝記錄。$\r$\n$\r$\n請先執行舊版的解除安裝程式，完成移除後再重新安裝。"
        StrCmp $BlockReason "service" 0 +2
            StrCpy $4 "Windows 服務 YehOpenCodeVoice 仍然存在。$\r$\n$\r$\n請先移除舊版服務（解除安裝舊版或執行 --uninstall-service），再重新安裝。"
        StrCmp $BlockReason "process" 0 +2
            StrCpy $4 "主程式 YehOpenCodeVoice.exe 正在執行中。$\r$\n$\r$\n請先關閉執行中的主程式，再重新執行安裝程式。"
        IfSilent init_blocked_silent
        MessageBox MB_OK|MB_ICONSTOP "$4$\r$\n$\r$\n請先完成移除後，再重新執行安裝程式。"
        Abort
    init_blocked_silent:
        SetErrorLevel 2
        Abort
    ${EndIf}
FunctionEnd

; ---- Single install options page: fixed empty location, desktop shortcut ----
Function InstallPageCreate
    !insertmacro MUI_HEADER_TEXT "安裝 ${APP_NAME}" "請確認安裝設定。"
    nsDialogs::Create 1018
    Pop $0
    ${If} $0 == error
        Abort
    ${EndIf}

    ${NSD_CreateLabel} 0 0 100% 12u "安裝位置："
    Pop $0

    ${NSD_CreateText} 0 14u 76% 13u "${INSTALL_DIR}"
    Pop $InstallDirEdit
    ${NSD_Edit_SetReadOnly} $InstallDirEdit 1

    ${NSD_CreateButton} 78% 14u 22% 13u "瀏覽(&R)..."
    Pop $0
    EnableWindow $0 0

    ${NSD_CreateCheckbox} 0 40u 100% 14u "建立桌面捷徑"
    Pop $DesktopCheck
    ${NSD_Check} $DesktopCheck

    nsDialogs::Show
FunctionEnd

Function InstallPageLeave
    StrCpy $INSTDIR "${INSTALL_DIR}"
    ${NSD_GetState} $DesktopCheck $0
    StrCpy $DesktopEnable $0
FunctionEnd

; ---- Finish page: only a short confirmation and the Finish button ----
Function FinishPageCreate
    !insertmacro MUI_HEADER_TEXT "安裝完成" "${APP_NAME} ${VERSION} 已安裝完成。"
    nsDialogs::Create 1018
    Pop $0
    ${If} $0 == error
        Abort
    ${EndIf}

    ${NSD_CreateLabel} 0 0u 100% 32u "${APP_NAME} 已安裝完成。$\r$\n語音模型（SenseVoice int8 + Silero VAD）已一併放入 models\sherpa。$\r$\n驗證頁預設廣告圖已放入 ads（可用同名 PNG 覆蓋替換）。"
    Pop $0

    GetDlgItem $0 $HWNDPARENT 1
    SendMessage $0 ${WM_SETTEXT} 0 "STR:完成(&F)"
    nsDialogs::Show
FunctionEnd

; ---- Install section ----
Section "Install" SecInstall
    SetShellVarContext all
    StrCpy $INSTDIR "${INSTALL_DIR}"

    ; Re-check right before writing in case a file appeared while the page
    ; was open. The target must still be absent or completely empty.
    StrCpy $2 ""
    FindFirst $0 $1 "$INSTDIR\*"
    dir_recheck_loop:
        StrCmp $1 "" dir_recheck_done
        StrCmp $1 "." dir_recheck_next
        StrCmp $1 ".." dir_recheck_next
        StrCpy $2 "nonempty"
        Goto dir_recheck_done
    dir_recheck_next:
        FindNext $0 $1
        Goto dir_recheck_loop
    dir_recheck_done:
        FindClose $0
    ${If} $2 == "nonempty"
        IfSilent +2
        MessageBox MB_OK|MB_ICONSTOP "目標資料夾必須完全空白。安裝已中止；請先移除其中的檔案後再重新執行安裝程式。"
        SetErrorLevel 2
        Abort
    ${EndIf}

    SetOutPath "$INSTDIR"
    File "/oname=YehOpenCodeVoice.exe" "..\exe\YehOpenCodeVoice.exe"
    File "/oname=HOWTO.html" "..\doc\HOWTO.html"
    SetOutPath "$INSTDIR\doc"
    File "/oname=AI-REMOTE-CONTROL.md" "..\doc\AI-REMOTE-CONTROL.md"
    SetOutPath "$INSTDIR\licenses"
    File "/oname=THIRD-PARTY-NOTICES.txt" "..\licenses\THIRD-PARTY-NOTICES.txt"

    ; Fixed verification-page ad images (16:9, replaceable by same-named PNG).
    SetOutPath "$INSTDIR\ads"
    File "/oname=ad-320x180.png" "assets\ads\ad-320x180.png"
    File "/oname=ad-480x270.png" "assets\ads\ad-480x270.png"
    File "/oname=ad-640x360.png" "assets\ads\ad-640x360.png"
    File "/oname=ad-960x540.png" "assets\ads\ad-960x540.png"
    SetOutPath "$INSTDIR"

    ; Official sherpa-onnx v2.0.4 WASM bundle: SenseVoice int8 + Silero VAD.
    SetOutPath "$INSTDIR\models\sherpa"
    File "..\models\sherpa\sherpa-onnx-online-stream.js"
    File "..\models\sherpa\sherpa-onnx-asr.js"
    File "..\models\sherpa\sherpa-onnx-vad.js"
    File "..\models\sherpa\sherpa-onnx-wasm-main-vad-asr.js"
    File "..\models\sherpa\sherpa-onnx-wasm-main-vad-asr.wasm"
    File "..\models\sherpa\sherpa-onnx-wasm-main-vad-asr.data"
    SetOutPath "$INSTDIR"

    CreateDirectory "$INSTDIR\data\opentunnel\default"
    CreateDirectory "$INSTDIR\config"
    CreateDirectory "$INSTDIR\logs"

    WriteUninstaller "${UNINSTALLER}"

    ; Start menu shortcuts
    CreateDirectory "$SMPROGRAMS\YehOpenCodeVoice"
    CreateShortcut "$SMPROGRAMS\YehOpenCodeVoice\YehOpenCodeVoice.lnk" "$INSTDIR\YehOpenCodeVoice.exe" "" "$INSTDIR\YehOpenCodeVoice.exe" 0
    CreateShortcut "$SMPROGRAMS\YehOpenCodeVoice\使用手冊 HOWTO.lnk" "$INSTDIR\HOWTO.html"
    CreateShortcut "$SMPROGRAMS\YehOpenCodeVoice\解除安裝 YehOpenCodeVoice.lnk" "${UNINSTALLER}"

    ${If} $DesktopEnable == 1
        CreateShortcut "$DESKTOP\YehOpenCodeVoice.lnk" "$INSTDIR\YehOpenCodeVoice.exe" "" "$INSTDIR\YehOpenCodeVoice.exe" 0
    ${Else}
        Delete "$DESKTOP\YehOpenCodeVoice.lnk"
    ${EndIf}

    ; Add/Remove Programs entry
    WriteRegStr HKLM "${UNINSTKEY}" "DisplayName" "${APP_NAME}"
    WriteRegStr HKLM "${UNINSTKEY}" "DisplayVersion" "${VERSION}"
    WriteRegStr HKLM "${UNINSTKEY}" "Publisher" "${COMPANY}"
    WriteRegStr HKLM "${UNINSTKEY}" "DisplayIcon" "$INSTDIR\YehOpenCodeVoice.exe,0"
    WriteRegStr HKLM "${UNINSTKEY}" "InstallLocation" "$INSTDIR"
    WriteRegStr HKLM "${UNINSTKEY}" "UninstallString" '"${UNINSTALLER}"'
    WriteRegStr HKLM "${UNINSTKEY}" "QuietUninstallString" '"${UNINSTALLER}" /S'
    WriteRegDWORD HKLM "${UNINSTKEY}" "NoModify" 1
    WriteRegDWORD HKLM "${UNINSTKEY}" "NoRepair" 1
SectionEnd

; ---- Uninstall section ----
Function un.onInit
    StrCpy $INSTDIR "${INSTALL_DIR}"
FunctionEnd

Section "Uninstall"
    SetShellVarContext all
    StrCpy $INSTDIR "${INSTALL_DIR}"

    ; Stop and remove the service before deleting the executable.
    ${If} ${FileExists} "$INSTDIR\YehOpenCodeVoice.exe"
        nsExec::Exec '"$INSTDIR\YehOpenCodeVoice.exe" --uninstall-service'
        Pop $0
    ${EndIf}
    ; Safety net: never leave the logon tray task behind after uninstall.
    nsExec::Exec 'schtasks /Delete /TN "YehOpenCodeVoice-Tray" /F'
    Pop $0
    ; Close any running control panel so its executable is not locked.
    nsExec::Exec 'taskkill /F /IM YehOpenCodeVoice.exe'
    Pop $0
    Sleep 300

    Delete "$DESKTOP\YehOpenCodeVoice.lnk"
    Delete "$SMPROGRAMS\YehOpenCodeVoice\YehOpenCodeVoice.lnk"
    Delete "$SMPROGRAMS\YehOpenCodeVoice\使用手冊 HOWTO.lnk"
    Delete "$SMPROGRAMS\YehOpenCodeVoice\解除安裝 YehOpenCodeVoice.lnk"
    RMDir "$SMPROGRAMS\YehOpenCodeVoice"

    Delete "$INSTDIR\YehOpenCodeVoice.exe"
    Delete "$INSTDIR\HOWTO.html"
    Delete "$INSTDIR\doc\AI-REMOTE-CONTROL.md"
    RMDir "$INSTDIR\doc"
    Delete "$INSTDIR\licenses\THIRD-PARTY-NOTICES.txt"
    RMDir "$INSTDIR\licenses"
    Delete "${UNINSTALLER}"
    DeleteRegKey HKLM "${UNINSTKEY}"

    ; Remove the whole ads folder explicitly, including any user-replaced images.
    RMDir /r "$INSTDIR\ads"

    ; Clean uninstall: remove the whole installation folder (program, models,
    ; config, logs, data, url.txt and anything else left inside).
    RMDir /r "$INSTDIR"
SectionEnd

; ---- Uninstall finish page ----
Function un.UnFinishPageCreate
    !insertmacro MUI_HEADER_TEXT "解除安裝完成" "${APP_NAME} 已從這台電腦移除"
    nsDialogs::Create 1018
    Pop $0
    ${If} $0 == error
        Abort
    ${EndIf}

    ${NSD_CreateLabel} 0 0u 100% 15u "${APP_NAME} 已解除安裝。"
    Pop $0

    GetDlgItem $0 $HWNDPARENT 1
    SendMessage $0 ${WM_SETTEXT} 0 "STR:完成(&F)"
    nsDialogs::Show
FunctionEnd
