#!/usr/bin/env pwsh
#Requires -Version 7

# Assert fields of the result the stub engine recorded for one post_id
# (sc-132990), polling GET /_control/postbacks until POST_ID has a postback or
# TIMEOUT_SECONDS pass. FIELDS is one "name=value" per line, each compared
# with the body's top-level field as text ("True"/"False" for booleans, as
# hermetic-assert-twin reads them). Only the named fields are printed: a
# body's output can run to the output ceiling. POSTBACK_PATH, when set, is
# the request path the postback must have arrived on (sc-139472: a
# postback_url template). Env: ENGINE_URL, POST_ID, FIELDS, TIMEOUT_SECONDS,
# POSTBACK_PATH.
$deadline = (Get-Date).AddSeconds([int]$env:TIMEOUT_SECONDS)
$entry = $null
$lastError = ''
while ($true) {
  try {
    # Unroll the array Invoke-RestMethod hands back as one value (see
    # hermetic-assert-postbacks).
    $all = @(Invoke-RestMethod -Method Get -Uri "$($env:ENGINE_URL)/_control/postbacks" -TimeoutSec 30 | ForEach-Object { $_ })
    $entry = $all | Where-Object { $_.post_id -eq $env:POST_ID } | Select-Object -First 1
    $lastError = ''
  } catch {
    $lastError = $_.Exception.Message
  }
  if ($entry -or (Get-Date) -ge $deadline) { break }
  Start-Sleep -Seconds 2
}
if (-not $entry) {
  if ($lastError) { Write-Output "last control-surface error: $lastError" }
  Write-Error "no postback arrived for $($env:POST_ID) within $($env:TIMEOUT_SECONDS) s"
  exit 1
}
$failures = @()
if ($env:POSTBACK_PATH) {
  Write-Output "$($env:POST_ID) arrived on '$($entry.path)'"
  if ($entry.path -ne $env:POSTBACK_PATH) {
    $failures += "the postback arrived on '$($entry.path)', expected '$($env:POSTBACK_PATH)'"
  }
}
foreach ($line in ($env:FIELDS -split "`n")) {
  $line = $line.Trim()
  if (-not $line) { continue }
  $name, $want = $line -split '=', 2
  $got = $entry.body.$name
  Write-Output "$($env:POST_ID).$name = '$got'"
  if ("$got" -ne $want) {
    $failures += "$name is '$got', expected '$want'"
  }
}
if ($failures.Count -gt 0) {
  $failures | ForEach-Object { Write-Output "FAIL: $_" }
  Write-Error "the result posted back for $($env:POST_ID) is not what the scenario expects"
  exit 1
}
