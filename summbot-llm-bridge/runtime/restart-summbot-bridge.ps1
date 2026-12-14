$root = Split-Path -Parent $MyInvocation.MyCommand.Path
powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $root 'stop-summbot-bridge.ps1')
powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $root 'start-summbot-bridge.ps1')
