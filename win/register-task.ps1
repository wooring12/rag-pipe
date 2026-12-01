# Register (or remove) a Windows scheduled task that starts ragpipe at boot. ASCII only.
# No extra tools: uses the built-in Task Scheduler. Run from an administrator PowerShell.
# Usage:  powershell -NoProfile -ExecutionPolicy Bypass -File register-task.ps1            (register)
#         powershell -NoProfile -ExecutionPolicy Bypass -File register-task.ps1 -Remove    (remove)
# The task runs "ragpipe.exe up" as SYSTEM, with no time limit, and is restarted if it fails.
param([string]$Dir = $PSScriptRoot, [string]$TaskName = 'ragpipe', [switch]$Remove)
$ErrorActionPreference = 'Stop'
$Dir = (Resolve-Path $Dir).Path.TrimEnd('\')
function Say($t) { Write-Output ("[task] " + $t) }
$id = [Security.Principal.WindowsIdentity]::GetCurrent()
if (-not (New-Object Security.Principal.WindowsPrincipal $id).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { throw 'run this from an administrator PowerShell' }
if ($Remove) {
  if (Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue) { Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false; Say "removed: $TaskName" } else { Say "not registered: $TaskName" }
  exit 0
}
if (-not (Test-Path (Join-Path $Dir 'ragpipe.env'))) { throw 'ragpipe.env not found: run install.ps1 first' }
$action = New-ScheduledTaskAction -Execute (Join-Path $Dir 'ragpipe.exe') -Argument 'up' -WorkingDirectory $Dir
$trigger = New-ScheduledTaskTrigger -AtStartup
# ExecutionTimeLimit 0 = never stop it (the default would end the task after 72 hours)
$settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1) `
  -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable -MultipleInstances IgnoreNew
$principal = New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest
Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger -Settings $settings -Principal $principal -Force | Out-Null
$t = Get-ScheduledTask -TaskName $TaskName
Say ("registered: " + $t.TaskName + " state=" + $t.State + " run_as=" + $t.Principal.UserId + " trigger=" + $t.Triggers[0].CimClass.CimClassName)
Say ("action: " + $t.Actions[0].Execute + " " + $t.Actions[0].Arguments)
Say 'it starts at the next boot. To start now: start.ps1'
