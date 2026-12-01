@echo off
rem ============================================================
rem  Durlinks background start (with port-in-use checks; logs to run\logs\server.log)
rem  File encoding: GBK / ANSI; do not save as UTF-8 or cmd shows garbled text
rem ============================================================
setlocal
title Durlinks Server (background)
cd /d "%~dp0..\..\run" 2>nul
if errorlevel 1 (
    echo [x] run directory not found; verify the script location: deploy\windows\
    pause
    exit /b 1
)
if not exist "durlinks-server.exe" (
    echo [x] run\durlinks-server.exe does not exist; build it first
    pause
    exit /b 1
)
if not exist "logs" mkdir "logs"

set "FORCE="
set "NO_PAUSE="
:parse_args
if "%~1"=="" goto args_done
if /i "%~1"=="-force" set "FORCE=1"
if /i "%~1"=="-y" set "NO_PAUSE=1"
shift
goto parse_args
:args_done

call :getpid 8788 PID_ADMIN
call :getpid 8789 PID_PUBLIC
set "ADMIN_OURS="
set "PUBLIC_OURS="
if defined PID_ADMIN call :is_ours %PID_ADMIN% ADMIN_OURS
if defined PID_PUBLIC call :is_ours %PID_PUBLIC% PUBLIC_OURS

if defined FORCE (
    if defined ADMIN_OURS goto force_stop
    if defined PUBLIC_OURS goto force_stop
)

if defined PID_ADMIN if defined PID_PUBLIC if "%PID_ADMIN%"=="%PID_PUBLIC%" if defined ADMIN_OURS (
    echo [i] Service already running: PID %PID_ADMIN% (durlinks-server.exe^)
    echo     Public site http://localhost:8789
    echo     Admin site  http://localhost:8788
    echo     No need to start again; to restart use start-background.bat -force
    if not defined NO_PAUSE pause
    exit /b 0
)

if defined PID_ADMIN goto port_conflict
if defined PID_PUBLIC goto port_conflict
goto ready

:force_stop
echo [i] Stopping the old instance durlinks-server.exe ...
taskkill /f /im durlinks-server.exe >nul 2>&1
%SystemRoot%\System32\timeout.exe /t 2 >nul 2>&1
call :getpid 8788 PID_ADMIN
call :getpid 8789 PID_PUBLIC
if defined PID_ADMIN goto port_conflict
if defined PID_PUBLIC goto port_conflict
goto ready

:port_conflict
echo [x] Port already in use; cannot start:
if defined PID_ADMIN echo     8788 admin    PID=%PID_ADMIN%
if defined PID_PUBLIC echo     8789 public   PID=%PID_PUBLIC%
echo     If it is an old instance of this project, run stop.bat, or restart with -force.
echo     If it is another program, end that process, or change the Ports settings in run\appsettings.json.
if not defined NO_PAUSE pause
exit /b 1

:ready
echo [i] Starting the service in the background; logs: run\logs\server.log
start "durlinks-server" /min cmd /c "durlinks-server.exe >> logs\server.log 2>&1"

rem Wait for both ports to listen (up to 20 seconds) to avoid a false success caused by an old instance
set /a TRY=0
:waitloop
set /a TRY+=1
call :getpid 8788 PID_ADMIN
call :getpid 8789 PID_PUBLIC
if defined PID_ADMIN if defined PID_PUBLIC goto started
if %TRY% GEQ 20 goto failed
%SystemRoot%\System32\timeout.exe /t 1 >nul 2>&1
goto waitloop

:started
echo [ok] Service started
echo      Admin site  http://localhost:8788
echo      Public site http://localhost:8789
echo      To stop the service, run stop.bat
if not defined NO_PAUSE pause
exit /b 0

:failed
echo [x] Start failed or timed out; check run\logs\server.log
if defined PID_ADMIN echo      8788 already listening PID=%PID_ADMIN%
if defined PID_PUBLIC echo      8789 already listening PID=%PID_PUBLIC%
if not defined NO_PAUSE pause
exit /b 1

:getpid
set "%2="
for /f "tokens=5" %%P in ('netstat -ano -p tcp ^| findstr /R /C:":%1 .*LISTENING"') do set "%2=%%P"
exit /b

:is_ours
set "%2="
for /f "tokens=1" %%N in ('tasklist /nh /fi "PID eq %~1" 2^>nul ^| findstr /i "durlinks-server.exe"') do set "%2=1"
exit /b
