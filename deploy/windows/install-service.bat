@echo off
rem ============================================================
rem  Register durlinks-server.exe as a Windows service (auto-start on boot, auto-restart on crash)
rem  Usage: right-click -> Run as administrator
rem  File encoding: GBK / ANSI
rem ============================================================
setlocal
set "SERVICE=DurlinksDemo"
set "BASE=%~dp0..\..\run"
for %%I in ("%BASE%") do set "BASE=%%~fI"
set "EXE=%BASE%\durlinks-server.exe"

net session >nul 2>&1
if errorlevel 1 (
    echo [x] Administrator privileges required: right-click this file -^> Run as administrator
    if not "%~1"=="-y" pause
    exit /b 1
)
if not exist "%EXE%" (
    echo [x] Not found: %EXE%
    echo     Run deploy\go\build-local.sh to build first, or place the exe into the run\ directory
    if not "%~1"=="-y" pause
    exit /b 1
)

sc query %SERVICE% >nul 2>&1
if not errorlevel 1 (
    echo [i] A service with the same name already exists; stopping and deleting the old service first
    sc stop %SERVICE% >nul 2>&1
    %SystemRoot%\System32\timeout.exe /t 3 >nul
    sc delete %SERVICE% >nul 2>&1
    %SystemRoot%\System32\timeout.exe /t 2 >nul
)

rem -base explicitly sets the working directory: the default cwd of a service is System32,
rem and without it appsettings.json will not be found
sc create %SERVICE% binPath= "\"%EXE%\" -base \"%BASE%\"" start= auto DisplayName= "Durlinks Demo" >nul
if errorlevel 1 (
    echo [x] Failed to create the service
    if not "%~1"=="-y" pause
    exit /b 1
)
sc description %SERVICE% "Durlinks link repository (public 8789 / admin 8788)" >nul
rem Auto-restart on crash: 5s / 10s / 30s, failure counter resets after one day
sc failure %SERVICE% reset= 86400 actions= restart/5000/restart/10000/restart/30000 >nul
sc start %SERVICE% >nul

echo [ok] Service installed and started: %SERVICE%
echo      Admin site http://localhost:8788   Public site http://localhost:8789
echo      To uninstall, run uninstall-service.bat
if not "%~1"=="-y" pause
