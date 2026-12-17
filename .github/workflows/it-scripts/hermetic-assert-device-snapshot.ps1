# Assert the stub broker's view of the device (sc-126322), polling
# GET /_control/devices/{id} until every given expectation holds or
# TIMEOUT_SECONDS pass. Env: ENGINE_URL, DEVICE_ID, TIMEOUT_SECONDS, and any of
# DELIVERED, INFLIGHT, QUEUED (exact counts), MIN_PUBACKS,
# MIN_SUBSCRIBE_REFUSALS (sc-149475) and, for a generic MQTT broker
# (sc-139471), MIN_AUTH_REFUSALS (floors).
$deadline = (Get-Date).AddSeconds([int]$env:TIMEOUT_SECONDS)
function Test-Snapshot($s) {
  if ($env:DELIVERED -and [int]$s.delivered -ne [int]$env:DELIVERED) { return "delivered=$($s.delivered), expected $($env:DELIVERED)" }
  if ($env:INFLIGHT -and [int]$s.inflight -ne [int]$env:INFLIGHT) { return "inflight=$($s.inflight), expected $($env:INFLIGHT)" }
  if ($env:QUEUED -and [int]$s.queued -ne [int]$env:QUEUED) { return "queued=$($s.queued), expected $($env:QUEUED)" }
  if ($env:MIN_PUBACKS -and [int]$s.pubacks -lt [int]$env:MIN_PUBACKS) { return "pubacks=$($s.pubacks), expected at least $($env:MIN_PUBACKS)" }
  if ($env:MIN_AUTH_REFUSALS -and [int]$s.auth_refusals -lt [int]$env:MIN_AUTH_REFUSALS) { return "auth_refusals=$($s.auth_refusals), expected at least $($env:MIN_AUTH_REFUSALS)" }
  if ($env:MIN_SUBSCRIBE_REFUSALS -and [int]$s.subscribe_refusals -lt [int]$env:MIN_SUBSCRIBE_REFUSALS) { return "subscribe_refusals=$($s.subscribe_refusals), expected at least $($env:MIN_SUBSCRIBE_REFUSALS)" }
  return ''
}
$snap = $null
$problem = 'no snapshot'
while ($true) {
  try {
    $snap = Invoke-RestMethod -Method Get -Uri "$($env:ENGINE_URL)/_control/devices/$($env:DEVICE_ID)" -TimeoutSec 30
    $problem = Test-Snapshot $snap
  } catch {
    $problem = $_.Exception.Message
  }
  if (-not $problem -or (Get-Date) -ge $deadline) { break }
  Start-Sleep -Seconds 2
}
if ($snap) { Write-Output "$($env:DEVICE_ID): $($snap | ConvertTo-Json -Compress)" }
if ($problem) {
  Write-Error "the broker's snapshot of $($env:DEVICE_ID) is not what the scenario expects: $problem"
  exit 1
}
