@echo off
chcp 65001 >nul
cd /d "%~dp0"
set GITID=-c user.name="NIX4-fr" -c user.email="NIX4-fr@users.noreply.github.com"
git add server
git %GITID% commit -m "Server update"
git %GITID% pull --rebase origin main
if errorlevel 1 (echo PULL FAILED & pause & exit /b 1)
git push origin main
if errorlevel 1 (echo UPLOAD FAILED) else (echo UPLOAD DONE - Render updates in a few minutes)
pause
