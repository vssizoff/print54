Unicode true

!ifndef APP_VERSION
  !define APP_VERSION "0.1.0"
!endif
!ifndef APP_VERSION_QUAD
  !define APP_VERSION_QUAD "0.1.0.0"
!endif

!include "MUI2.nsh"
!include "LogicLib.nsh"
!include "x64.nsh"

Name "Print54"
OutFile "Print54-Setup-${APP_VERSION}.exe"
InstallDir "$PROGRAMFILES64\Print54"
InstallDirRegKey HKLM "Software\Print54" "InstallDir"
RequestExecutionLevel admin
SetCompressor /SOLID lzma
BrandingText "Print54 ${APP_VERSION}"

VIProductVersion "${APP_VERSION_QUAD}"
VIAddVersionKey "ProductName" "Print54"
VIAddVersionKey "FileDescription" "Print54 installer"
VIAddVersionKey "FileVersion" "${APP_VERSION_QUAD}"
VIAddVersionKey "ProductVersion" "${APP_VERSION}"
VIAddVersionKey "CompanyName" "Print54"
VIAddVersionKey "LegalCopyright" "Print54"

Icon "print54.ico"
!define MUI_ICON "print54.ico"
!define MUI_UNICON "print54.ico"
!define MUI_ABORTWARNING
!define MUI_FINISHPAGE_TEXT "Print54 установлен.$\r$\n$\r$\nСлужба Print54Service запущена и будет стартовать вместе с Windows. Ярлык Print54 добавлен на рабочий стол; интерфейс также будет открываться при входе пользователя в систему.$\r$\n$\r$\nПри первом запуске зарегистрируйте ПК через интерфейс Print54, введя адрес сервера и одноразовый токен из Telegram-бота."

!insertmacro MUI_PAGE_WELCOME
!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_PAGE_FINISH

!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES

!insertmacro MUI_LANGUAGE "Russian"
!insertmacro MUI_LANGUAGE "English"

Var DataDir

Function .onInit
  ${IfNot} ${RunningX64}
    MessageBox MB_ICONSTOP|MB_OK "Print54 поддерживает только 64-разрядную Windows 10/11."
    Abort
  ${EndIf}
  SetRegView 64
FunctionEnd

Function un.onInit
  SetRegView 64
FunctionEnd

Function CheckWebView2
  ReadRegStr $0 HKLM "SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}" "pv"
  ReadRegStr $1 HKCU "SOFTWARE\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}" "pv"
  ${If} $0 != ""
    Return
  ${EndIf}
  ${If} $1 != ""
    Return
  ${EndIf}

  !ifdef WEBVIEW2_BOOTSTRAPPER
    DetailPrint "Установка Microsoft Edge WebView2 Runtime..."
    ExecWait '"$PLUGINSDIR\MicrosoftEdgeWebview2Setup.exe" /silent /install' $2
    ReadRegStr $0 HKLM "SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}" "pv"
    ReadRegStr $1 HKCU "SOFTWARE\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}" "pv"
    ${If} $0 != ""
      Return
    ${EndIf}
    ${If} $1 != ""
      Return
    ${EndIf}
    MessageBox MB_ICONSTOP|MB_OK "Не удалось установить Microsoft Edge WebView2 Runtime (код $2). Установите его вручную и повторите установку Print54."
    Abort
  !else
    MessageBox MB_YESNO|MB_ICONEXCLAMATION "Для работы интерфейса Print54 требуется Microsoft Edge WebView2 Runtime. Открыть страницу загрузки?" IDYES open_download
    Abort
open_download:
    ExecShell "open" "https://developer.microsoft.com/microsoft-edge/webview2/"
    Abort
  !endif
FunctionEnd

Section "Print54" SecMain
  InitPluginsDir

  !ifdef WEBVIEW2_BOOTSTRAPPER
    File /oname=$PLUGINSDIR\MicrosoftEdgeWebview2Setup.exe "MicrosoftEdgeWebview2Setup.exe"
  !endif

  Call CheckWebView2

  DetailPrint "Остановка предыдущих процессов Print54..."
  nsExec::ExecToLog 'taskkill /F /IM print54-desktop.exe'
  nsExec::ExecToLog 'sc.exe stop Print54Service'
  Sleep 2000

  SetShellVarContext all
  SetOutPath "$INSTDIR"
  File "printservice.exe"
  File "print54-desktop.exe"
  File "print54.ico"
  WriteUninstaller "$INSTDIR\Uninstall.exe"

  ReadEnvStr $DataDir "ProgramData"
  ${If} $DataDir == ""
    StrCpy $DataDir "C:\ProgramData"
  ${EndIf}
  StrCpy $DataDir "$DataDir\Print54"
  CreateDirectory "$DataDir"
  nsExec::ExecToLog 'icacls "$DataDir" /inheritance:r /grant:r "*S-1-5-18:(OI)(CI)F" "*S-1-5-32-544:(OI)(CI)F"'

  DetailPrint "Регистрация службы Print54Service..."
  nsExec::ExecToLog 'sc.exe delete Print54Service'
  Sleep 1000
  nsExec::ExecToLog 'sc.exe create Print54Service binPath= "\"$INSTDIR\printservice.exe\" run" start= auto DisplayName= "Print54 Print Service"'
  Pop $0
  ${If} $0 != 0
    nsExec::ExecToLog 'sc.exe config Print54Service binPath= "\"$INSTDIR\printservice.exe\" run" start= auto DisplayName= "Print54 Print Service"'
    Pop $0
    ${If} $0 != 0
      MessageBox MB_ICONSTOP|MB_OK "Не удалось зарегистрировать службу Print54Service (код $0)."
      Abort
    ${EndIf}
  ${EndIf}
  nsExec::ExecToLog 'sc.exe description Print54Service "Print54 local print service"'
  nsExec::ExecToLog 'sc.exe failure Print54Service reset= 86400 actions= restart/5000/restart/15000/restart/60000'
  nsExec::ExecToLog 'sc.exe start Print54Service'
  Pop $0
  ${If} $0 != 0
    MessageBox MB_ICONEXCLAMATION|MB_OK "Служба Print54Service зарегистрирована, но не запустилась автоматически (код $0). Проверьте журнал служб Windows или перезагрузите компьютер."
  ${EndIf}
  Sleep 500

  CreateDirectory "$SMPROGRAMS\Print54"
  CreateShortCut "$SMPROGRAMS\Print54\Print54.lnk" "$INSTDIR\print54-desktop.exe" "" "$INSTDIR\print54.ico"
  CreateShortCut "$SMPROGRAMS\Print54\Удалить Print54.lnk" "$INSTDIR\Uninstall.exe"
  CreateShortCut "$DESKTOP\Print54.lnk" "$INSTDIR\print54-desktop.exe" "" "$INSTDIR\print54.ico"

  WriteRegStr HKLM "Software\Print54" "InstallDir" "$INSTDIR"
  WriteRegStr HKLM "Software\Microsoft\Windows\CurrentVersion\Run" "Print54" '"$INSTDIR\print54-desktop.exe"'

  WriteRegStr HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\Print54" "DisplayName" "Print54"
  WriteRegStr HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\Print54" "DisplayVersion" "${APP_VERSION}"
  WriteRegStr HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\Print54" "Publisher" "Print54"
  WriteRegStr HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\Print54" "DisplayIcon" "$INSTDIR\print54.ico"
  WriteRegStr HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\Print54" "InstallLocation" "$INSTDIR"
  WriteRegStr HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\Print54" "UninstallString" '"$INSTDIR\Uninstall.exe"'
  WriteRegStr HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\Print54" "QuietUninstallString" '"$INSTDIR\Uninstall.exe" /S'
  WriteRegDWORD HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\Print54" "NoModify" 1
  WriteRegDWORD HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\Print54" "NoRepair" 1
SectionEnd

Section "Uninstall"
  SetShellVarContext all
  nsExec::ExecToLog 'taskkill /F /IM print54-desktop.exe'
  nsExec::ExecToLog 'sc.exe stop Print54Service'
  Sleep 1500
  nsExec::ExecToLog 'sc.exe delete Print54Service'
  Sleep 500

  Delete "$INSTDIR\printservice.exe"
  Delete "$INSTDIR\print54-desktop.exe"
  Delete "$INSTDIR\print54.ico"
  Delete "$INSTDIR\Uninstall.exe"
  RMDir "$INSTDIR"

  Delete "$SMPROGRAMS\Print54\Print54.lnk"
  Delete "$SMPROGRAMS\Print54\Удалить Print54.lnk"
  RMDir "$SMPROGRAMS\Print54"
  Delete "$DESKTOP\Print54.lnk"

  DeleteRegValue HKLM "Software\Microsoft\Windows\CurrentVersion\Run" "Print54"
  DeleteRegKey HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\Print54"
  DeleteRegKey HKLM "Software\Print54"

  ReadEnvStr $DataDir "ProgramData"
  ${If} $DataDir == ""
    StrCpy $DataDir "C:\ProgramData"
  ${EndIf}
  StrCpy $DataDir "$DataDir\Print54"
  MessageBox MB_YESNO|MB_ICONQUESTION "Удалить локальные данные Print54 (очередь, настройки и регистрацию ПК)?" IDNO keep_data
  RMDir /r "$DataDir"
keep_data:
SectionEnd
