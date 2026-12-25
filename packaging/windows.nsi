Unicode True
!include "MUI2.nsh"
!include "LogicLib.nsh"
!include "FileFunc.nsh"
!include "WinVer.nsh"
!include "x64.nsh"
ManifestDPIAware True
RequestExecutionLevel user
Name "YUE Workbench"
OutFile "${YUE_OUT}"
InstallDir "$LOCALAPPDATA\Programs\YUE Workbench"
InstallDirRegKey HKCU "Software\YUE Workbench" "InstallPath"
SetCompressor /SOLID lzma
!ifdef YUE_WINDOWS_AUTHENTICODE_PS
  !uninstfinalize 'powershell.exe -NoProfile -NonInteractive -File "${YUE_WINDOWS_AUTHENTICODE_PS}" -Action Sign -Path "%1"' = 0
!endif
!ifndef YUE_VERSION
  !define YUE_VERSION "1.0.0"
!endif
VIProductVersion "${YUE_VERSION}.0"
VIAddVersionKey /LANG=1033 "ProductName" "YUE AI Workbench"
!ifdef YUE_WINDOWS_AUTHENTICODE_PS
  VIAddVersionKey /LANG=1033 "FileDescription" "YUE AI Workbench Setup"
!else
  VIAddVersionKey /LANG=1033 "FileDescription" "YUE AI Workbench Community Setup"
!endif
VIAddVersionKey /LANG=1033 "LegalCopyright" "YUE AI Workbench Contributors"
VIAddVersionKey /LANG=1033 "FileVersion" "${YUE_VERSION}"
!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_INSTFILES
!define MUI_FINISHPAGE_TITLE "YUE AI Workbench Installed"
!define MUI_FINISHPAGE_TEXT "Launch the YUE Desktop Assistant to connect to your workbench, configure local AI clients (Codex, Claude Code, Cursor, Qwen Code, OpenCode, Gemini CLI, Cherry Studio), and sync team skills. If yue-onboard.json is placed beside Setup, the portal URL is pre-filled automatically."
!define MUI_FINISHPAGE_RUN "$INSTDIR\YUE-Workbench.exe"
!define MUI_FINISHPAGE_RUN_PARAMETERS "-gui"
!define MUI_FINISHPAGE_RUN_TEXT "Open YUE Desktop Assistant"
!insertmacro MUI_PAGE_FINISH
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "English"
!insertmacro MUI_LANGUAGE "SimpChinese"

Function .onInit
  StrCpy $R0 "YUE Workbench 需要 Windows 10 或 Windows 11 x64，请联系企业 IT 获取适用的安装包。"
  ${IfNot} ${AtLeastWin10}
    Goto reject
  ${EndIf}
  ${IfNot} ${IsNativeAMD64}
    Goto reject
  ${EndIf}

  ; Query TOKEN_USER from the current process. The three well-known service
  ; identities are machine contexts, including when Setup is run silently.
  StrCpy $R0 "请在员工登录账户中安装 YUE Workbench。"
  System::Call 'advapi32::OpenProcessToken(p -1,i 8,*p .r0)i.r1'
  ${If} $1 = 0
    Goto reject
  ${EndIf}
  System::Alloc 128
  Pop $2
  System::Call 'advapi32::GetTokenInformation(p r0,i 1,p r2,i 128,*i .r3)i.r1'
  System::Call 'kernel32::CloseHandle(p r0)'
  ${If} $1 = 0
    System::Free $2
    Goto reject
  ${EndIf}
  System::Call '*$2(p.r3)'
  System::Call 'advapi32::IsWellKnownSid(p r3,i 22)i.r1'
  System::Call 'advapi32::IsWellKnownSid(p r3,i 23)i.r4'
  System::Call 'advapi32::IsWellKnownSid(p r3,i 24)i.r5'
  System::Free $2
  ${If} $1 <> 0
  ${OrIf} $4 <> 0
  ${OrIf} $5 <> 0
    Goto reject
  ${EndIf}
  Return

reject:
  IfSilent +2
    MessageBox MB_OK|MB_ICONSTOP "$R0"
  SetErrorLevel 5
  Quit
FunctionEnd

!ifdef YUE_BIN_EXE
; Keep PATH out of NSIS strings. Preserve unexpanded variables and the registry
; value kind. Only undo an entry this installer actually appended.
!macro UpdateYuePath remove
  System::Call 'kernel32::SetEnvironmentVariableW(w "YUE_SETUP_DIR", w "$INSTDIR") i.r0'
  ${If} $0 <> 0
    ClearErrors
    ExecWait `"$SYSDIR\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -NonInteractive -Command "\
      $$ErrorActionPreference='Stop'; $$d=$$env:YUE_SETUP_DIR; if(!$$d -or $$d.Contains(';')){exit 1}; \
      $$cu=[Microsoft.Win32.Registry]::CurrentUser; $$e=$$cu.OpenSubKey('Environment', $$true); if($$null -eq $$e){exit 1}; \
      $$app=$$cu.OpenSubKey('Software\YUE Workbench', $$true); \
      $$p=$$e.GetValue('Path', $$null, 'DoNotExpandEnvironmentNames'); $$k='ExpandString'; \
      if($$null -ne $$p){$$k=$$e.GetValueKind('Path'); if($$k -notin 'String','ExpandString'){exit 1}}; \
      $$a=@($$p -split ';'); \
      if(${remove}){if($$null -ne $$app -and $$app.GetValue('AddedPath') -eq $$d -and $$a -contains $$d){$$e.SetValue('Path',(($$a -ne $$d) -join ';'),$$k)}} \
      elseif($$a -notcontains $$d){if($$p){$$p+=';'}; $$e.SetValue('Path',($$p+$$d),$$k); if($$null -eq $$app){$$app=$$cu.CreateSubKey('Software\YUE Workbench')}; $$app.SetValue('AddedPath',$$d)}"` $1
    ${If} ${Errors}
    ${OrIf} $1 != 0
      DetailPrint "Could not update the user PATH. Check Environment Variables."
    ${Else}
      SendMessage ${HWND_BROADCAST} ${WM_SETTINGCHANGE} 0 "STR:Environment" /TIMEOUT=2000
    ${EndIf}
    System::Call 'kernel32::SetEnvironmentVariableW(w "YUE_SETUP_DIR", p 0)'
  ${EndIf}
!macroend
!endif

Section "Install"
  SetShellVarContext current
  SetOutPath "$INSTDIR"
  File "${YUE_EXE}"
!ifdef YUE_CLI_EXE
  File "${YUE_CLI_EXE}"
!endif
!ifdef YUE_BIN_EXE
  File /oname=yue.exe "${YUE_BIN_EXE}"
!endif
  WriteRegStr HKCU "Software\Classes\yue" "" "URL:YUE Workbench Protocol"
  WriteRegStr HKCU "Software\Classes\yue" "URL Protocol" ""
  WriteRegStr HKCU "Software\Classes\yue\DefaultIcon" "" '"$INSTDIR\YUE-Workbench.exe",0'
  WriteRegStr HKCU "Software\Classes\yue\shell\open\command" "" '"$INSTDIR\YUE-Workbench.exe" "%1"'
  File "${YUE_NOTICE}"
  ; Copy optional sidecar enterprise onboarding config (never embedded inside signed Setup.exe).
  ${If} ${FileExists} "$EXEDIR\yue-onboard.json"
    CopyFiles /SILENT "$EXEDIR\yue-onboard.json" "$INSTDIR\yue-onboard.json"
  ${EndIf}
  WriteUninstaller "$INSTDIR\Uninstall.exe"
  CreateShortCut "$SMPROGRAMS\YUE Workbench.lnk" "$INSTDIR\YUE-Workbench.exe" "-gui"
  WriteRegStr HKCU "Software\YUE Workbench" "InstallPath" "$INSTDIR"
!ifdef YUE_BIN_EXE
  !insertmacro UpdateYuePath 0
!endif
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\YUE Workbench" "DisplayName" "YUE Workbench"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\YUE Workbench" "DisplayVersion" "${YUE_VERSION}"
  WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\YUE Workbench" "UninstallString" '$\"$INSTDIR\Uninstall.exe$\"'
  WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\YUE Workbench" "NoModify" 1
SectionEnd

Section "Uninstall"
  SetShellVarContext current
  IfSilent silentCleanup askCleanup

askCleanup:
  MessageBox MB_YESNO|MB_DEFBUTTON2|MB_ICONQUESTION "是否同时清理本机受管内容？$\r$\n清理范围包括可核验的企业 Codex 设置、技能和运行包，以及本机绑定凭证。员工文档、会话历史及个人技能会保留。$\r$\n选择「否」仅卸载部署器。" IDYES cleanManaged IDNO keepManaged

silentCleanup:
  ${GetParameters} $0
  ClearErrors
  ${GetOptions} $0 "/CLEANMANAGED" $1
  IfErrors keepManaged
  StrCmp $1 "" cleanManaged keepManaged

cleanManaged:
  ClearErrors
  ExecWait '"$INSTDIR\YUE-Workbench.exe" -confirm-clean-managed cleanup' $2
  IfErrors cleanFailed
  StrCmp $2 "0" cleanDone
  StrCmp $2 "4" cleanRetained cleanFailed

cleanDone:
  IfSilent keepManaged
  MessageBox MB_OK|MB_ICONINFORMATION "已清理可核验的本机受管内容，可以继续卸载。"
  Goto keepManaged

cleanRetained:
  IfSilent keepManaged
  MessageBox MB_OK|MB_ICONINFORMATION "已完成清理。设备上修改过或归属未确认的内容已保留。"
  Goto keepManaged

cleanFailed:
  IfSilent +2
    MessageBox MB_OK|MB_ICONSTOP "本机清理未完成，部署器已保留。请关闭占用文件的程序后重试，或选择仅卸载部署器。"
  SetErrorLevel 6
  Abort

keepManaged:
!ifdef YUE_BIN_EXE
  !insertmacro UpdateYuePath 1
  Delete "$INSTDIR\yue.exe"
!endif
  Delete "$SMPROGRAMS\YUE Workbench.lnk"
  DeleteRegKey HKCU "Software\Classes\yue"
!ifdef YUE_CLI_EXE
  Delete "$INSTDIR\yue-agent.exe"
!endif
  Delete "$INSTDIR\YUE-Workbench.exe"
  Delete "$INSTDIR\THIRD-PARTY-NOTICES.txt"
  Delete "$INSTDIR\yue-onboard.json"
  Delete "$INSTDIR\Uninstall.exe"
  DeleteRegKey HKCU "Software\YUE Workbench"
  DeleteRegKey HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\YUE Workbench"
  RMDir "$INSTDIR"
SectionEnd
