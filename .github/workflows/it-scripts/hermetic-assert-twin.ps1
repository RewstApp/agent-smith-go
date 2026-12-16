# Assert a value in the device twin the stub broker holds for the device
# (sc-129687), polling GET /_control/devices/{id}/twin until the value matches
# or TIMEOUT_SECONDS pass. Env: ENGINE_URL, DEVICE_ID, PROPERTY (a dotted path
# into the reported properties, e.g. "health.journal.degraded"; a segment may
# index an array, "commands.in_flight[0].post_id", or be "Count" for an array's
# length), and either EXPECTED (the value as text: "True"/"False" for booleans,
# a number, or a string), MIN (a numeric floor the value must reach,
# sc-129689) or MATCH (a regular expression the text must match, sc-143992),
# plus TIMEOUT_SECONDS.
# With TOPIC set the document is instead the message retained on that topic of
# the generic broker (sc-143992), GET /_control/retained?topic=: the agent's
# state, which has the twin's shape, or its presence. It must have been
# retained at QoS 1, and DEVICE_ID is not read.
$deadline = (Get-Date).AddSeconds([int]$env:TIMEOUT_SECONDS)
function Get-Property($obj, [string]$path) {
  $cur = $obj
  foreach ($part in ($path -split '\.')) {
    if ($null -eq $cur) { return $null }
    if ($part -match '^(?<name>[^\[]+)\[(?<index>\d+)\]$') {
      $arr = @($cur.($Matches['name']))
      $i = [int]$Matches['index']
      if ($i -ge $arr.Count) { return $null }
      $cur = $arr[$i]
    } elseif ($part -eq 'Count') {
      $cur = @($cur).Count
    } else {
      $cur = $cur.$part
    }
  }
  return $cur
}
function Test-Expectation($value) {
  if ($null -eq $value) { return $false }
  if ($env:MIN) { return ([double]$value -ge [double]$env:MIN) }
  if ($env:MATCH) { return ("$value" -match $env:MATCH) }
  return ("$value" -eq $env:EXPECTED)
}
$source = if ($env:TOPIC) { "retained on $($env:TOPIC)" } else { 'twin' }
$document = $null
$actual = $null
$lastError = ''
while ($true) {
  try {
    if ($env:TOPIC) {
      $message = Invoke-RestMethod -Method Get -Uri "$($env:ENGINE_URL)/_control/retained?topic=$([uri]::EscapeDataString($env:TOPIC))" -TimeoutSec 30
      if (-not $message.retain -or [int]$message.qos -ne 1) {
        Write-Error "the message on $($env:TOPIC) was published at QoS $($message.qos), retain=$($message.retain); expected QoS 1, retained"
        exit 1
      }
      $document = $message.payload
    } else {
      $twin = Invoke-RestMethod -Method Get -Uri "$($env:ENGINE_URL)/_control/devices/$($env:DEVICE_ID)/twin" -TimeoutSec 30
      $document = $twin.reported
    }
    $actual = Get-Property $document $env:PROPERTY
    $lastError = ''
  } catch {
    $lastError = $_.Exception.Message
  }
  if (Test-Expectation $actual) { break }
  if ((Get-Date) -ge $deadline) { break }
  Start-Sleep -Seconds 2
}
if ($lastError) { Write-Output "last control-surface error: $lastError" }
$want = if ($env:MIN) { "at least $($env:MIN)" } elseif ($env:MATCH) { "a match for $($env:MATCH)" } else { "'$($env:EXPECTED)'" }
if (-not (Test-Expectation $actual)) {
  if ($document) { Write-Output "reported properties: $($document | ConvertTo-Json -Compress -Depth 10)" }
  Write-Error "$source property $($env:PROPERTY) is '$actual', expected $want"
  exit 1
}
Write-Output "$source property $($env:PROPERTY) = $actual (expected $want)"
