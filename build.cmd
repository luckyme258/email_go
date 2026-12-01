@echo off
setlocal
cd /d "%~dp0"
go build -trimpath -ldflags "-s -w" -o email_go.exe .
if errorlevel 1 (
  echo build failed
  exit /b 1
)
echo built: email_go.exe
