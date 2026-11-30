#!/usr/bin/env pwsh
#Requires -Version 7

# Deliver a cancel request (sc-132990) for the command whose post_id is TARGET,
# through the stub engine's control surface as a raw payload in the shape the
# engine sends: {"cancel": TARGET, "post_id": POST_ID}. POST_ID is the
# request's own, the one the agent posts what it found back to. Env:
# ENGINE_URL, DEVICE_ID, TARGET, POST_ID.
if (-not $env:TARGET -or -not $env:POST_ID) {
  Write-Error 'TARGET and POST_ID are required'
  exit 1
}
$payload = @{ cancel = $env:TARGET; post_id = $env:POST_ID }
$body = @{ device_id = $env:DEVICE_ID; payload = $payload } | ConvertTo-Json -Compress
$resp = Invoke-RestMethod -Method Post -Uri "$($env:ENGINE_URL)/_control/enqueue" -ContentType 'application/json' -Body $body -TimeoutSec 30
Write-Output "cancel request $($env:POST_ID) for $($env:TARGET) enqueued as $($resp.id)"
