@echo off
chcp 65001 >nul
title Xenoverse 2 Revamp - update server
cd /d "%~dp0"
where git >nul 2>nul || (echo Git is not installed. & pause & exit /b 1)
set GITID=-c user.name="NIX4-fr" -c user.email="NIX4-fr@users.noreply.github.com"
git add server README.md
git %GITID% commit -m "Server 1.1: themes for every entry, original game theme, launcher releases"
git %GITID% pull --rebase origin main
if errorlevel 1 (echo. & echo === PULL FAILED === & pause & exit /b 1)
git push origin main
echo.
if errorlevel 1 (echo === UPLOAD FAILED ===) else (echo === UPLOAD DONE - Render will update the server in a few minutes ===)
echo.
pause
