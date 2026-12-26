; SPDX-License-Identifier: AGPL-3.0-or-later
; Inno Setup script for the OpenPanda Windows installer.
;
; Built by scripts/build-windows-installer.ps1, which passes:
;   /DSourceDir=<staging dir with panda.exe, adapters\, drivers\, extensions\, legal files>
;   /DMyVersion=<version>   /DMyArch=<amd64|arm64>
;
; The installer's AppId is OpenPandaNode, the same identifier the logon task
; and the auto-start entry use, so an install, an upgrade and an uninstall all
; address one installation.

#define MyAppName "OpenPanda"
#define MyAppExeName "panda.exe"

#ifndef MyVersion
  #define MyVersion "0.0.0"
#endif
#ifndef MyArch
  #define MyArch "amd64"
#endif
#ifndef SourceDir
  #define SourceDir "."
#endif

[Setup]
AppId=OpenPandaNode
AppName={#MyAppName}
AppVersion={#MyVersion}
AppPublisher=OpenPanda
DefaultDirName={autopf}\OpenPanda
DefaultGroupName={#MyAppName}
#if MyArch == "arm64"
ArchitecturesAllowed=arm64
ArchitecturesInstallIn64BitMode=arm64
#else
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
#endif
PrivilegesRequired=lowest
OutputDir=.
OutputBaseFilename=panda-{#MyVersion}-windows-{#MyArch}-setup
Compression=lzma2/fast
SolidCompression=yes
WizardStyle=modern
DisableProgramGroupPage=yes
UninstallDisplayIcon={app}\{#MyAppExeName}

[Languages]
#ifdef HaveChineseSimplified
Name: "chinesesimp"; MessagesFile: "compiler:Languages\ChineseSimplified.isl"
#endif
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
Name: "autostart"; Description: "登录时自动启动 OpenPanda 托盘"; GroupDescription: "附加任务"; Flags: unchecked

[Files]
Source: "{#SourceDir}\panda.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\adapters\*"; DestDir: "{app}\adapters"; Flags: ignoreversion recursesubdirs createallsubdirs
Source: "{#SourceDir}\drivers\*"; DestDir: "{app}\drivers"; Flags: ignoreversion recursesubdirs createallsubdirs skipifsourcedoesntexist
Source: "{#SourceDir}\extensions\*"; DestDir: "{app}\extensions"; Flags: ignoreversion recursesubdirs createallsubdirs skipifsourcedoesntexist
Source: "{#SourceDir}\LICENSE"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\NOTICE"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\THIRD_PARTY_NOTICES.md"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\COMMERCIAL.md"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#SourceDir}\LICENSING.md"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{group}\OpenPanda 控制台"; Filename: "{app}\{#MyAppExeName}"; Parameters: "web"
Name: "{group}\OpenPanda 托盘"; Filename: "{app}\{#MyAppExeName}"; Parameters: "tray --with-web"
Name: "{group}\卸载 OpenPanda"; Filename: "{uninstallexe}"

[Registry]
; The auto-start entry the task above installs. The name is the node's
; identifier, shared with the logon task scripts/install.ps1 registers.
Root: HKCU; Subkey: "Software\Microsoft\Windows\CurrentVersion\Run"; ValueType: string; ValueName: "OpenPandaNode"; ValueData: """{app}\{#MyAppExeName}"" tray --with-web"; Flags: uninsdeletevalue; Tasks: autostart

[Run]
Filename: "{app}\{#MyAppExeName}"; Parameters: "tray --with-web --open-browser"; Description: "启动 OpenPanda 托盘与控制台"; Flags: nowait postinstall skipifsilent

[UninstallDelete]
; What the app may have left inside the directories this installer created.
; The application directory itself is kept: a config or data directory the
; user pointed here is theirs.
Type: filesandordirs; Name: "{app}\adapters"
Type: filesandordirs; Name: "{app}\drivers"
Type: filesandordirs; Name: "{app}\extensions"

[Code]
// The logon task scripts/install.ps1 registers under the same name would
// start a second tray next to the Run entry. One auto-start per name: when
// this installer adds its own, the older task goes.
procedure CurStepChanged(CurStep: TSetupStep);
var
  ResultCode: Integer;
begin
  if CurStep = ssPostInstall then
    if WizardIsTaskSelected('autostart') then
      Exec(ExpandConstant('{sys}\schtasks.exe'), '/Delete /TN OpenPandaNode /F', '', SW_HIDE, ewWaitUntilTerminated, ResultCode);
end;
