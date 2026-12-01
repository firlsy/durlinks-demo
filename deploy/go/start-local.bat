@echo off
rem Start the Go server locally (Windows)
setlocal
cd /d "%~dp0\..\..\run"
if not exist durlinks-server.exe (
  echo [x] durlinks-server.exe not found; run deploy\go\build-local.sh first
  pause
  exit /b 1
)
echo Public site http://localhost:8789
echo Admin site  http://localhost:8788
echo Closing this window does not stop the service; to stop it, end durlinks-server.exe in Task Manager
start "durlinks-server" durlinks-server.exe
