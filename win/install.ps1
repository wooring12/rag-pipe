# ragpipe install (offline, no admin tools needed). ASCII only: Windows PowerShell 5 reads
# BOM-less scripts in the system code page, so non-ASCII text here would break parsing.
#
# Usage:   powershell -NoProfile -ExecutionPolicy Bypass -File install.ps1
# What it does (safe to run again; it never overwrites an existing ragpipe.env or database):
#   1. checks that every part of the bundle is present
#   2. unpacks llama\llama-*-bin-win-cpu-x64.zip into llama\ (if not unpacked yet)
#   3. puts the Visual C++ runtime DLLs next to llama-server.exe when Windows has none
#   4. creates data\ and logs\
#   5. writes ragpipe.env with a random DB password and API token (only if missing)
param([string]$Dir = $PSScriptRoot)
$ErrorActionPreference = 'Stop'
$Dir = (Resolve-Path $Dir).Path.TrimEnd('\')
function Say($t) { Write-Output ("[install] " + $t) }
function Need($rel) { if (-not (Test-Path (Join-Path $Dir $rel))) { throw "missing: $rel (bundle is incomplete)" } }

# 1. bundle check
Need 'ragpipe.exe'; Need 'config\profiles.json'; Need 'config\converters.json'
Need 'tools'; Need 'pgsql\Library\bin\pg_ctl.exe'; Need 'pgsql\Library\bin\initdb.exe'
Need 'pgsql\Library\lib\vector.dll'; Need 'models'
$model = Get-ChildItem (Join-Path $Dir 'models') -Filter *.gguf | Sort-Object Name | Select-Object -First 1
if (-not $model) { throw 'missing: models\*.gguf' }
$conv = Get-Content (Join-Path $Dir 'config\converters.json') -Raw -Encoding UTF8 | ConvertFrom-Json
foreach ($p in $conv.PSObject.Properties) {
  if ($p.Name.StartsWith('_')) { continue }
  $tool = @($p.Value)[0]
  if (-not (Test-Path (Join-Path $Dir "tools\$tool.exe"))) { throw "missing: tools\$tool.exe (needed for $($p.Name))" }
}
Say "bundle ok: $Dir"

# 2. embedding server
$llama = Join-Path $Dir 'llama'
if (-not (Test-Path "$llama\llama-server.exe")) {
  $zip = Get-ChildItem $llama -Filter 'llama-*-bin-win-cpu-x64.zip' -ErrorAction SilentlyContinue | Select-Object -First 1
  if (-not $zip) { throw 'missing: llama\llama-server.exe and no llama\llama-*-bin-win-cpu-x64.zip to unpack' }
  Say "unpacking $($zip.Name)"
  Expand-Archive -Path $zip.FullName -DestinationPath $llama -Force
  if (-not (Test-Path "$llama\llama-server.exe")) { throw 'llama-server.exe not found after unpacking' }
}

# 3. Visual C++ runtime: llama-server.exe exits with 0xC0000135 when these DLLs are absent.
#    A clean Windows 10 has none in System32; the pgsql folder ships a copy, so reuse it.
$copied = @()
foreach ($src in @((Join-Path $Dir 'pgsql\Library\bin'), (Join-Path $Dir 'pgsql'))) {
  foreach ($d in (Get-ChildItem $src -Filter *.dll -ErrorAction SilentlyContinue | Where-Object { $_.Name -match '^(vcruntime140|msvcp140|vcomp140|concrt140)' })) {
    if ((Test-Path "$env:WINDIR\System32\$($d.Name)") -or (Test-Path "$llama\$($d.Name)")) { continue }
    Copy-Item $d.FullName "$llama\" -Force; $copied += $d.Name
  }
}
if ($copied.Count) { Say ("VC runtime copied next to llama-server.exe: " + ($copied -join ', ')) } else { Say 'VC runtime: already available' }

# 4. folders
New-Item -ItemType Directory -Force (Join-Path $Dir 'data'), (Join-Path $Dir 'data\files'), (Join-Path $Dir 'logs') | Out-Null

# 5. settings file
$envFile = Join-Path $Dir 'ragpipe.env'
if (Test-Path $envFile) {
  Say 'ragpipe.env exists: kept as is'
} else {
  function Rand($n) { $b = New-Object byte[] $n; $r = [Security.Cryptography.RandomNumberGenerator]::Create(); $r.GetBytes($b); $r.Dispose(); return (($b | ForEach-Object { $_.ToString('x2') }) -join '') }
  $lines = @(
    '# ragpipe settings. One KEY=VALUE per line. {DIR} = the folder this file is in.',
    '# Lines starting with # are the built-in defaults; remove the # and change the value to override.',
    '# Restart after editing:  stop.ps1  then  start.ps1',
    '',
    '# --- access ---',
    'RAGPIPE_LISTEN=127.0.0.1:4560',
    'RAGPIPE_URL=http://127.0.0.1:4560',
    ('RAGPIPE_API_TOKEN=' + (Rand 24)),
    '',
    '# --- chunking / embedding / search ---',
    '# chunk size and overlap are estimated token counts',
    'RAGPIPE_CHUNK_TOKENS=512',
    'RAGPIPE_CHUNK_OVERLAP=50',
    '# chunks sent to the embedding server in one request',
    'RAGPIPE_EMBED_BATCH=16',
    '# documents processed at the same time',
    'RAGPIPE_WORKERS=2',
    '# number of search results when the caller does not say',
    'RAGPIPE_SEARCH_TOP_K=5',
    '#RAGPIPE_MAX_ATTEMPTS=3',
    '#RAGPIPE_MAX_UPLOAD_MB=200',
    '#RAGPIPE_CONVERT_TIMEOUT_SEC=300',
    '',
    '# --- embedding model: a name from config\profiles.json ---',
    '#   bge-m3-local      = small model on this PC''s CPU (started by ragpipe)',
    '#   qwen3-8b-endpoint = large model behind an HTTP endpoint (edit base_url in profiles.json)',
    'RAGPIPE_ACTIVE_PROFILE=bge-m3-local',
    '#RAGPIPE_EMBED_API_KEY=',
    '',
    '# --- database started by ragpipe (PostgreSQL + pgvector, this PC only) ---',
    'RAGPIPE_PG_BIN={DIR}\pgsql\Library\bin',
    'RAGPIPE_PG_DATA={DIR}\data\pgdata',
    'RAGPIPE_PG_PORT=54329',
    ('RAGPIPE_PG_PASSWORD=' + (Rand 24)),
    '# to use a database that already exists elsewhere: comment out the 4 lines above and set',
    '#RAGPIPE_DATABASE_URL=postgres://USER:PASSWORD@HOST:5432/DBNAME',
    '',
    '# --- embedding server started by ragpipe (needed only for bge-m3-local) ---',
    'RAGPIPE_LLAMA_BIN={DIR}\llama\llama-server.exe',
    ('RAGPIPE_LLAMA_MODEL={DIR}\models\' + $model.Name),
    'RAGPIPE_LLAMA_PORT=4561',
    '# default: all CPU cores',
    '#RAGPIPE_LLAMA_THREADS=8',
    '',
    '# --- folders (defaults shown) ---',
    '#RAGPIPE_FILES_DIR={DIR}\data\files',
    '#RAGPIPE_LOG_DIR={DIR}\logs',
    '#RAGPIPE_TOOLS_DIR={DIR}\tools',
    '#RAGPIPE_CONVERTERS_FILE={DIR}\config\converters.json',
    '#RAGPIPE_PROFILES_FILE={DIR}\config\profiles.json'
  )
  [IO.File]::WriteAllLines($envFile, $lines, (New-Object Text.UTF8Encoding $false))
  # the file holds the DB password and API token: readable by administrators, SYSTEM and the installing user only
  & icacls $envFile /inheritance:r /grant:r 'SYSTEM:(F)' 'Administrators:(F)' ($env:USERNAME + ':(R)') | Out-Null
  Say 'ragpipe.env created (random DB password and API token)'
}
Say 'done. next: start.ps1 (or register-task.ps1 for start at boot)'
