$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $MyInvocation.MyCommand.Path
$run = Join-Path $root 'run'
$bridgeExe = Join-Path $root 'summbot-llm-bridge.exe'
if (!(Test-Path -LiteralPath $bridgeExe)) { throw 'summbot-llm-bridge.exe not found' }
New-Item -ItemType Directory -Force -Path $run | Out-Null
$env:LISTEN_ADDR = ':8766'
$env:PASEO_BIN = 'paseo'
$env:PASEO_PROVIDER = 'devin/swe-2-flash-high'
$env:SUMMBOT_MODEL = 'swe-2-flash-high'
$env:PASEO_WORKSPACE = ''
$env:WORKSPACE_DIR = (Join-Path $root 'workspace')
$env:WORKSPACE_ID_FILE = (Join-Path $run 'workspace.id')
$env:AGENT_TITLE = 'SummBot isolated LLM'
$env:ALLOWED_CIDR = '172.18.0.0/16,192.168.176.0/20'
$env:TURN_TIMEOUT = '180s'
$env:AUTH_TOKEN = ''
$stdout = Join-Path $root 'bridge.log'
$stderr = Join-Path $root 'bridge.err'
$existing = Get-NetTCPConnection -State Listen -LocalPort 8766 -ErrorAction SilentlyContinue
if ($existing) { throw 'Port 8766 is already in use' }
$p = Start-Process -FilePath $bridgeExe -WorkingDirectory $root -RedirectStandardOutput $stdout -RedirectStandardError $stderr -WindowStyle Hidden -PassThru
$p.Id | Out-File -LiteralPath (Join-Path $run 'bridge.pid') -Encoding ascii
