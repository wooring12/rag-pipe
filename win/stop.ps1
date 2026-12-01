# Stop ragpipe cleanly (API, embedding server, database). ASCII only.
# Usage:  powershell -NoProfile -ExecutionPolicy Bypass -File stop.ps1 [-Force]
#   -Force : if the clean stop does not finish, end the processes and stop the database with pg_ctl
param([string]$Dir = $PSScriptRoot, [int]$WaitSec = 120, [switch]$Force)
$ErrorActionPreference = 'Continue'
$Dir = (Resolve-Path $Dir).Path.TrimEnd('\')
function Say($t) { Write-Output ("[stop] " + $t) }
$exe = Join-Path $Dir 'ragpipe.exe'
function Mine($name) { @(Get-Process $name -ErrorAction SilentlyContinue | Where-Object { $_.Path -and $_.Path.StartsWith($Dir, [StringComparison]::OrdinalIgnoreCase) }) }

if ((Mine 'ragpipe').Count -eq 0) { Say 'ragpipe is not running' } else {
  & $exe down 2>&1 | ForEach-Object { Say $_ }
  $t0 = Get-Date
  while ((Mine 'ragpipe').Count -gt 0 -and ((Get-Date) - $t0).TotalSeconds -lt $WaitSec) { Start-Sleep 1 }
  if ((Mine 'ragpipe').Count -eq 0) { Say ("stopped in " + [int]((Get-Date) - $t0).TotalSeconds + " s") }
  elseif (-not $Force) { Say "still running after $WaitSec s (run again with -Force to end it)"; exit 1 }
}
if ($Force) {
  Mine 'ragpipe' | Stop-Process -Force
  Mine 'llama-server' | Stop-Process -Force
  $pgbin = Join-Path $Dir 'pgsql\Library\bin'; $data = Join-Path $Dir 'data\pgdata'
  foreach ($l in (Get-Content (Join-Path $Dir 'ragpipe.env') -Encoding UTF8 -ErrorAction SilentlyContinue)) {
    if ($l -match '^\s*RAGPIPE_PG_DATA\s*=\s*(.+?)\s*$') { $data = $Matches[1].Replace('{DIR}', $Dir) }
    if ($l -match '^\s*RAGPIPE_PG_BIN\s*=\s*(.+?)\s*$') { $pgbin = $Matches[1].Replace('{DIR}', $Dir) }
  }
  if (Test-Path (Join-Path $data 'postmaster.pid')) {
    $p = Start-Process -FilePath (Join-Path $pgbin 'pg_ctl.exe') -ArgumentList "stop -D `"$data`" -m fast -w -t 60" -NoNewWindow -PassThru -Wait
    Say ("pg_ctl stop exit=" + $p.ExitCode)
  }
}
$left = @(Mine 'ragpipe') + @(Mine 'llama-server') + @(Mine 'postgres')
if ($left.Count) { Say ("left running: " + (($left | ForEach-Object { $_.ProcessName + ':' + $_.Id }) -join ' ')); exit 1 }
Say 'nothing left running'
exit 0
