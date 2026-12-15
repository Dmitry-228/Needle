@echo off
setlocal
cd /d "%~dp0source"
where go >nul 2>nul || (
 echo Go 1.23+ is required: https://go.dev/dl/
 pause
 exit /b 1
)
set GOOS=windows
set GOARCH=amd64
set CGO_ENABLED=0
go build -buildvcs=false -trimpath -ldflags="-s -w -H=windowsgui" -o "%~dp0Needle.exe" .
if errorlevel 1 (
 echo Build failed.
 pause
 exit /b 1
)
echo Built Needle.exe
pause
