Durlinks Windows deployment scripts
================================================

File encoding notes (important)
  Every .bat in this directory is GBK / ANSI encoded, NOT UTF-8.
  After editing in an editor, remember to save as ANSI/GBK, otherwise the
  prompts become garbled. If saved as UTF-8, cmd also fails to parse the
  leading @echo off and prints mojibake.
  Seeing garbled text when opening these files in VS Code is normal (it
  decodes as UTF-8 by default); after editing, use Notepad's "Save As" with
  ANSI encoding.

Script overview
  start.bat              Foreground start with live logs; Ctrl+C stops (recommended for daily debugging)
  start-background.bat   Background start (minimized window); logs to run\logs\server.log
  stop.bat               Stop the service
  install-service.bat    Register as a Windows service (auto-start on boot + auto-restart on crash); requires admin
  uninstall-service.bat  Uninstall the service; requires admin

Port conflict handling
  Both start scripts check 8788/8789 first:
    - Already this project's durlinks-server.exe running: prints "service already
      running" and exits without starting a second copy;
    - Occupied by another program: prints the PID of the occupying process and refuses to start;
    - To force a restart: add -force, e.g. start.bat -force or start-background.bat -force,
      which first kills this project's durlinks-server.exe and then starts again
      (never kills other programs).

Directory prerequisites
  The scripts locate <repo root>\run\ relative to deploy\windows\; it must contain:
    durlinks-server.exe     Go build output (produced by deploy/go/build-local.sh)
    appsettings.json        Configuration (ports, database, JWT secret)
    data\                   Database directory
    wwwroot-user\           Public static site
    wwwroot-admin\          Admin static site

Ports
  8789  Public site (read-only)
  8788  Admin site (full permissions)

Silent mode
  All scripts accept a -y argument to skip the final pause, e.g.: start-background.bat -y
  Useful for scheduled tasks and other automation flows.

Service installation notes
  binPath carries a -base argument pointing to the run directory: the default working
  directory of a Windows service is C:/Windows/System32, and without an explicit base
  the service would fail to read appsettings.json and create an empty database under System32.
