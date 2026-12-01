# Start ragpipe (database + embedding server + API) in the background. ASCII only.
# Usage:  powershell -NoProfile -ExecutionPolicy Bypass -File start.ps1 [-WaitSec 600]
# If the scheduled task "ragpipe" is registered it is started through the task, so the
# database files are always touched by the same account.
param([string]$Dir = $PSScriptRoot, [int]$WaitSec = 600)
$ErrorActionPreference = 'Stop'
$Dir = (Resolve-Path $Dir).Path.TrimEnd('\')
function Say($t) { Write-Output ("[start] " + $t) }
$exe = Join-Path $Dir 'ragpipe.exe'
if (-not (Test-Path (Join-Path $Dir 'ragpipe.env'))) { throw 'ragpipe.env not found: run install.ps1 first' }
$listen = '127.0.0.1:4560'
foreach ($l in (Get-Content (Join-Path $Dir 'ragpipe.env') -Encoding UTF8)) { if ($l -match '^\s*RAGPIPE_LISTEN\s*=\s*(\S+)') { $listen = $Matches[1] } }
if ($listen.StartsWith(':')) { $listen = '127.0.0.1' + $listen }
function Up { try { return ([int](Invoke-WebRequest -Uri "http://$listen/healthz" -UseBasicParsing -TimeoutSec 3).StatusCode -eq 200) } catch { return $false } }

if (Up) { Say "already running on $listen"; exit 0 }
New-Item -ItemType Directory -Force (Join-Path $Dir 'logs') | Out-Null
$task = Get-ScheduledTask -TaskName 'ragpipe' -ErrorAction SilentlyContinue
if ($task) {
  Say 'starting through scheduled task "ragpipe"'
  Start-ScheduledTask -TaskName 'ragpipe'
} else {
  # Launch through WMI so the server is not a child of this shell: it keeps running when the
  # calling window, script or agent tool ends, and it does not hold the caller's output pipe open.
  Say 'starting ragpipe.exe up (detached, no window)'
  $out = Join-Path $Dir 'logs\up.out.log'; $err = Join-Path $Dir 'logs\up.err.log'
  $cmdline = 'cmd.exe /c ""' + $exe + '" up > "' + $out + '" 2> "' + $err + '""'
  $started = $false
  try {
    $si = New-CimInstance -ClassName Win32_ProcessStartup -ClientOnly -Property @{ ShowWindow = [uint16]0 }
    $res = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{ CommandLine = $cmdline; CurrentDirectory = $Dir; ProcessStartupInformation = $si }
    $started = ($res.ReturnValue -eq 0)
    if (-not $started) { Say ("WMI start returned " + $res.ReturnValue + ", falling back to Start-Process") }
  } catch { Say ("WMI start failed (" + $_.Exception.Message + "), falling back to Start-Process") }
  if (-not $started) {
    Start-Process -FilePath $exe -ArgumentList 'up' -WorkingDirectory $Dir -WindowStyle Hidden -RedirectStandardOutput $out -RedirectStandardError $err | Out-Null
  }
}
# first start creates the database and loads the model, so it can take a while
$t0 = Get-Date
while (-not (Up)) {
  if (((Get-Date) - $t0).TotalSeconds -gt $WaitSec) {
    Say "API did not answer within $WaitSec s. See logs\ragpipe.log, logs\up.err.log, logs\postgres.log, logs\embed-server.log"
    exit 1
  }
  if (-not $task -and -not (Get-Process ragpipe -ErrorAction SilentlyContinue)) {
    Say 'ragpipe.exe exited. Last lines of logs\up.err.log:'
    Get-Content (Join-Path $Dir 'logs\up.err.log') -Encoding UTF8 -Tail 5 -ErrorAction SilentlyContinue
    exit 1
  }
  Start-Sleep 2
}
Say ("API up after " + [int]((Get-Date) - $t0).TotalSeconds + " s; waiting for the embedding model")
$ready = $false
while (((Get-Date) - $t0).TotalSeconds -le $WaitSec) {
  $st = (& $exe status 2>$null) -join ''
  if ($st -match '"embedding_ready":true') { $ready = $true; break }
  Start-Sleep 3
}
if ($ready) { Say ("ready after " + [int]((Get-Date) - $t0).TotalSeconds + " s"); exit 0 }
Say 'API is up but the embedding server is not ready. Documents stay queued until it is. See logs\embed-server.log'
exit 2
