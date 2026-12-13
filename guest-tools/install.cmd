@echo off
rem The guest tools step for a Windows guest. It runs once and leaves nothing running. Asks before each change; "install.cmd /yes"
rem asks nothing, does not pause and returns the result as its exit code (0 done, 1 failed, 2 usage, or the exit code of
rem NVIDIA's installer when it fails). An unknown option, /existing with /uninstall or /keepdriver
rem without /uninstall prints the usage line and returns 2, as install.sh does.
rem "/existing:patch" or "/existing:replace" chooses what happens to an installed NVIDIA driver without a question.
rem "/allowdriverupdates" leaves out the block on driver installs for the NVIDIA vGPU device (and lifts one of the tools).
rem "/forcepatch" overrides the Ampere-only auto-skip and applies the driver setting and file patches anyway.
rem "install.cmd /uninstall" (uninstall.cmd) removes NVIDIA's driver and the changes; "/keepdriver" keeps NVIDIA's driver.
rem This file and its folder are read once, here: the argument loop's shift also shifts %0, so %~dp0 and %~f0 after it name C:\.
setlocal
set "GS_SELF=%~f0"
set "GS_HERE=%~dp0"
set GS_YES=
set GS_ARGS=
set GS_ELEV_ARGS=
set GS_UN=
set GS_KEEP=
set GS_ALLOW=
set GS_EXISTING=
set GS_EXISTING_VAL=
set GS_FORCE=
:parse
:next
if "%~1"=="" goto check
set GS_OK=
for %%O in (/yes /uninstall /keepdriver /allowdriverupdates /forcepatch /existing:patch /existing:replace) do if /i "%~1"=="%%O" set GS_OK=1
if not defined GS_OK goto usage
if /i "%~1"=="/yes" if not defined GS_YES (set "GS_ARGS=%GS_ARGS% -Yes" & set "GS_ELEV_ARGS=%GS_ELEV_ARGS% /yes" & set GS_YES=1)
if /i "%~1"=="/uninstall" if not defined GS_UN (set "GS_ARGS=%GS_ARGS% -Uninstall" & set "GS_ELEV_ARGS=%GS_ELEV_ARGS% /uninstall" & set GS_UN=1)
if /i "%~1"=="/keepdriver" if not defined GS_KEEP (set "GS_ARGS=%GS_ARGS% -KeepDriver" & set "GS_ELEV_ARGS=%GS_ELEV_ARGS% /keepdriver" & set GS_KEEP=1)
if /i "%~1"=="/allowdriverupdates" if not defined GS_ALLOW (set "GS_ARGS=%GS_ARGS% -AllowDriverUpdates" & set "GS_ELEV_ARGS=%GS_ELEV_ARGS% /allowdriverupdates" & set GS_ALLOW=1)
if /i "%~1"=="/forcepatch" if not defined GS_FORCE (set "GS_ARGS=%GS_ARGS% -ForcePatch" & set "GS_ELEV_ARGS=%GS_ELEV_ARGS% /forcepatch" & set GS_FORCE=1)
if /i "%~1"=="/existing:patch" if /i "%GS_EXISTING_VAL%"=="replace" goto usage
if /i "%~1"=="/existing:patch" if not defined GS_EXISTING (set "GS_ARGS=%GS_ARGS% -Existing patch" & set "GS_ELEV_ARGS=%GS_ELEV_ARGS% /existing:patch" & set GS_EXISTING=1 & set GS_EXISTING_VAL=patch)
if /i "%~1"=="/existing:replace" if /i "%GS_EXISTING_VAL%"=="patch" goto usage
if /i "%~1"=="/existing:replace" if not defined GS_EXISTING (set "GS_ARGS=%GS_ARGS% -Existing replace" & set "GS_ELEV_ARGS=%GS_ELEV_ARGS% /existing:replace" & set GS_EXISTING=1 & set GS_EXISTING_VAL=replace)
shift
goto next
:check
if defined GS_UN if defined GS_EXISTING goto usage
if defined GS_UN if defined GS_FORCE goto usage
if defined GS_KEEP if not defined GS_UN goto usage
net session >nul 2>&1
if errorlevel 1 goto elevate
goto run
:elevate
if defined GS_YES (
	echo Administrator rights are needed.
	exit /b 1
)
echo Administrator rights are needed. Asking Windows for them...
if not defined GS_ELEV_ARGS goto elevate_plain
powershell -NoProfile -Command "try { $q = [char]34; $cmd = '/c ' + $q + $q + $env:GS_SELF + $q + $env:GS_ELEV_ARGS + $q; $p = Start-Process -Verb RunAs -Wait -PassThru -ErrorAction Stop -FilePath 'cmd.exe' -ArgumentList $cmd; exit $p.ExitCode } catch { Write-Host $_.Exception.Message; exit 1 }"
set GS_RC=%errorlevel%
if not "%GS_RC%"=="0" pause
exit /b %GS_RC%
:elevate_plain
powershell -NoProfile -Command "try { $q = [char]34; $cmd = '/c ' + $q + $q + $env:GS_SELF + $q + $q; $p = Start-Process -Verb RunAs -Wait -PassThru -ErrorAction Stop -FilePath 'cmd.exe' -ArgumentList $cmd; exit $p.ExitCode } catch { Write-Host $_.Exception.Message; exit 1 }"
set GS_RC=%errorlevel%
if not "%GS_RC%"=="0" pause
exit /b %GS_RC%
:usage
echo usage: install.cmd [/yes] [/existing:patch^|replace] [/allowdriverupdates] [/forcepatch]   (uninstall: uninstall.cmd [/yes] [/keepdriver])
if not defined GS_YES pause
exit /b 2
:run
powershell -NoProfile -ExecutionPolicy Bypass -File "%GS_HERE%windows\install.ps1"%GS_ARGS%
set GS_RC=%errorlevel%
if defined GS_YES exit /b %GS_RC%
echo.
if not "%GS_RC%"=="0" echo Finished with a problem (exit code %GS_RC%). See the messages above.
pause
exit /b %GS_RC%
