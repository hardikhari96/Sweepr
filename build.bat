@echo off
REM Build sweepr.exe from source. Requires Go (https://go.dev/dl/ or: winget install GoLang.Go)
cd /d "%~dp0"
go build -ldflags "-H windowsgui" -o sweepr.exe
if %errorlevel%==0 (
  echo Built sweepr.exe
) else (
  echo Build failed. Is Go installed? Try: winget install GoLang.Go
)
pause
