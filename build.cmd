@echo off
rem Build PuTTY and PuTTY Manager into ..\bin (see build.ps1).
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0build.ps1" %*
