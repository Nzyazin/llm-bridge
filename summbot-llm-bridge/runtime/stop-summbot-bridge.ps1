$ErrorActionPreference = 'SilentlyContinue'
Get-Process -Name 'summbot-llm-bridge' | Stop-Process -Force
