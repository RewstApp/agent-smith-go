#!/usr/bin/env pwsh
#Requires -Version 7

# Assert a command's result arrived on the generic broker's results topic
# (sc-143991), polling the stub broker's GET /_control/publishes?topic= until
# a message for POST_ID is there or TIMEOUT_SECONDS pass: published at QoS 1
# and not retained, the envelope holding exactly post_id and result, and the
# result's output containing OUTPUT_CONTAINS. The stand-in engine must have
# received no HTTPS postback for it. With ABSENT=true it instead asserts, once,
# that nothing for POST_ID has been published yet. Env: ENGINE_URL, TOPIC,
# POST_ID, OUTPUT_CONTAINS, TIMEOUT_SECONDS, ABSENT.
$uri = "$($env:ENGINE_URL)/_control/publishes?topic=$([uri]::EscapeDataString($env:TOPIC))"
$absent = $env:ABSENT -eq 'true'
$deadline = (Get-Date).AddSeconds([int]$env:TIMEOUT_SECONDS)
$mine = @()
$lastError = ''
while ($true) {
  try {
    # Unroll the array Invoke-RestMethod hands back as one value (see
    # hermetic-assert-postbacks).
    $all = @(Invoke-RestMethod -Method Get -Uri $uri -TimeoutSec 30 | ForEach-Object { $_ })
    $mine = @($all | Where-Object { $_.payload.post_id -eq $env:POST_ID })
    $lastError = ''
  } catch {
    $lastError = $_.Exception.Message
  }
  if ($absent -or $mine.Count -gt 0 -or (Get-Date) -ge $deadline) { break }
  Start-Sleep -Seconds 2
}
if ($lastError) {
  Write-Error "the stub broker's control surface failed: $lastError"
  exit 1
}
if ($absent) {
  if ($mine.Count -gt 0) {
    Write-Error "$($env:POST_ID) was published to $($env:TOPIC) already: $($mine | ConvertTo-Json -Compress -Depth 8)"
    exit 1
  }
  Write-Output "nothing for $($env:POST_ID) on $($env:TOPIC) yet"
  exit 0
}
if ($mine.Count -eq 0) {
  Write-Error "no result for $($env:POST_ID) arrived on $($env:TOPIC) within $($env:TIMEOUT_SECONDS) s"
  exit 1
}

$p = $mine[0]
$failures = @()
# At least once: a result whose PUBACK was lost is published again.
Write-Output "$($env:POST_ID): $($mine.Count) publish(es) on $($p.topic) from $($p.client_id), qos=$($p.qos) retain=$($p.retain)"
if ([int]$p.qos -ne 1) { $failures += "published at QoS $($p.qos), expected 1" }
if ($p.retain) { $failures += "published retained" }
$keys = (@($p.payload.PSObject.Properties.Name) | Sort-Object) -join ','
if ($keys -ne 'post_id,result') { $failures += "the envelope holds '$keys', expected 'post_id,result'" }
$output = "$($p.payload.result.output)"
Write-Output "$($env:POST_ID).result.output = '$($output.Trim())'"
if ($env:OUTPUT_CONTAINS -and -not $output.Contains($env:OUTPUT_CONTAINS)) {
  $failures += "the result's output does not contain '$($env:OUTPUT_CONTAINS)'"
}

$postbacks = @(Invoke-RestMethod -Method Get -Uri "$($env:ENGINE_URL)/_control/postbacks" -TimeoutSec 30 | ForEach-Object { $_ })
if (@($postbacks | Where-Object { $_.post_id -eq $env:POST_ID }).Count -gt 0) {
  $failures += "the engine also received an HTTPS postback for it"
}

if ($failures.Count -gt 0) {
  $failures | ForEach-Object { Write-Output "FAIL: $_" }
  Write-Error "the result published for $($env:POST_ID) is not what the scenario expects"
  exit 1
}
Write-Output "$($env:POST_ID) arrived on the broker in its envelope, and over the broker only"
