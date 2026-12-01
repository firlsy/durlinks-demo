@echo off
rem ============================================================
rem  Stop the Durlinks service
rem  File encoding: GBK / ANSI
rem ============================================================
setlocal
tasklist /fi "imagename eq durlinks-server.exe" 2>nul | findstr /i "durlinks-server.exe" >nul
if errorlevel 1 (
    echo [i] No running durlinks-server.exe found
    if not "%~1"=="-y" pause
    exit /b 0
)
taskkill /f /im durlinks-server.exe >nul 2>&1
if errorlevel 1 (
    echo [x] Stop failed; you may need to end it manually in Task Manager, or run this script as administrator
) else (
    echo [ok] durlinks-server.exe stopped
)
if not "%~1"=="-y" pause
