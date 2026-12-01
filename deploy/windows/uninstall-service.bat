@echo off
rem ============================================================
rem  Uninstall the Durlinks Windows service
rem  Usage: right-click -> Run as administrator
rem  File encoding: GBK / ANSI
rem ============================================================
setlocal
set "SERVICE=DurlinksDemo"

net session >nul 2>&1
if errorlevel 1 (
    echo [x] Administrator privileges required: right-click this file -^> Run as administrator
    if not "%~1"=="-y" pause
    exit /b 1
)

sc query %SERVICE% >nul 2>&1
if errorlevel 1 (
    echo [i] Service does not exist: %SERVICE%
    if not "%~1"=="-y" pause
    exit /b 0
)

sc stop %SERVICE% >nul 2>&1
%SystemRoot%\System32\timeout.exe /t 3 >nul
sc delete %SERVICE% >nul 2>&1
if errorlevel 1 (
    echo [x] Delete failed; the service may still be stopping. Retry later.
) else (
    echo [ok] Service deleted: %SERVICE%
)
if not "%~1"=="-y" pause
