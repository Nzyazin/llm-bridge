$ErrorActionPreference = 'Stop'
$package = Split-Path -Parent $MyInvocation.MyCommand.Path
$repoRoot = Split-Path -Parent $package
$runtime = 'C:\OSPanel\domains\Golang\llm-bridge-summbot'
$runtimeRun = Join-Path $runtime 'run'
$runtimeWorkspace = Join-Path $runtime 'workspace'
$exe = Join-Path $runtime 'summbot-llm-bridge.exe'
$nextExe = Join-Path $runtime 'summbot-llm-bridge.next.exe'
New-Item -ItemType Directory -Force -Path $runtime, $runtimeRun, $runtimeWorkspace | Out-Null
Copy-Item -LiteralPath (Join-Path $package 'workspace\agent-instructions.md') -Destination (Join-Path $runtimeWorkspace 'AGENTS.md') -Force
Copy-Item -Path (Join-Path $package 'runtime\*.ps1') -Destination $runtime -Force
Push-Location $repoRoot
try {
    go build -buildvcs=false -o $nextExe .\summbot-llm-bridge
} finally {
    Pop-Location
}
powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $runtime 'stop-summbot-bridge.ps1')
Move-Item -LiteralPath $nextExe -Destination $exe -Force
powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $runtime 'start-summbot-bridge.ps1')
