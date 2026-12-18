# Run the agent's --diagnostic --json (sc-132994) and assert the document it
# prints: the exit code, the ok of each named check, that the document's own
# verdict agrees with the exit code, and that no secret appears. Env:
# AGENT_BINARY (path to the agent binary), ORG_ID, EXPECT_EXIT (0 when every
# check passed, 2 when one failed), CHECKS (newline-separated name=true or
# name=false, e.g. hub.proxy_443=true) and optionally ABSENT (newline-separated
# substrings that must appear on neither stdout nor stderr, e.g. a proxy
# password) and DETAIL_NOT_AFTER (newline-separated name=path: the named
# check's detail must name the expiry, RFC 3339 in UTC as the agent writes it,
# of the first certificate in the PEM file at path, e.g.
# hub.broker_certificates=<the broker's CA file>; sc-143994). The document is
# parsed with ConvertFrom-Json, which every platform's pwsh has, rather than
# jq.
$expected = @(($env:CHECKS -split "`r?`n") | ForEach-Object { $_.Trim() } | Where-Object { $_ })
if ($expected.Count -eq 0) {
  Write-Error "CHECKS names no check; an empty assertion would pass whatever --diagnostic --json printed"
  exit 1
}
foreach ($entry in $expected) {
  if ($entry -notmatch '^[a-z0-9_.]+=(true|false)$') {
    Write-Error "CHECKS entry '$entry' is not name=true or name=false"
    exit 1
  }
}
if ($env:EXPECT_EXIT -notmatch '^[0-9]+$') {
  Write-Error "EXPECT_EXIT must be the exit code to expect, got '$($env:EXPECT_EXIT)'"
  exit 1
}
# Each expiry is read from its file before the agent runs, so a wrong path
# fails here rather than as a mismatch.
$expiries = @()
foreach ($entry in @(($env:DETAIL_NOT_AFTER -split "`r?`n") | ForEach-Object { $_.Trim() } | Where-Object { $_ })) {
  if ($entry -notmatch '^([a-z0-9_.]+)=(.+)$') {
    Write-Error "DETAIL_NOT_AFTER entry '$entry' is not name=path"
    exit 1
  }
  $checkName, $pemPath = $Matches[1], $Matches[2]
  try {
    $cert = [System.Security.Cryptography.X509Certificates.X509Certificate2]::CreateFromPem([IO.File]::ReadAllText($pemPath))
  } catch {
    Write-Error "DETAIL_NOT_AFTER: no certificate read from ${pemPath}: $($_.Exception.Message)"
    exit 1
  }
  $notAfter = $cert.NotAfter.ToUniversalTime().ToString("yyyy-MM-dd'T'HH:mm:ss'Z'", [Globalization.CultureInfo]::InvariantCulture)
  $expiries += [pscustomobject]@{ Name = $checkName; NotAfter = $notAfter }
}

# stdout carries the document alone; stderr is read separately so a line on
# it can never be mistaken for part of the JSON.
$errFile = [IO.Path]::GetTempFileName()
try {
  $stdout = (& $env:AGENT_BINARY --org-id $env:ORG_ID --diagnostic --json 2> $errFile | Out-String)
  $code = $LASTEXITCODE
  $stderr = [IO.File]::ReadAllText($errFile)
} finally {
  Remove-Item -Force $errFile -ErrorAction SilentlyContinue
}
Write-Output $stdout
if ($stderr.Trim()) { Write-Output "stderr: $stderr" }

$present = @()
foreach ($absent in @(($env:ABSENT -split "`r?`n") | Where-Object { $_ })) {
  if ($stdout.Contains($absent) -or $stderr.Contains($absent)) { $present += $absent }
}
if ($present.Count -gt 0) {
  Write-Error "--diagnostic --json output must not contain: $($present -join '; ')"
  exit 1
}
if ($code -ne [int]$env:EXPECT_EXIT) {
  Write-Error "--diagnostic --json exited $code, expected $($env:EXPECT_EXIT)"
  exit 1
}
try {
  $doc = $stdout | ConvertFrom-Json -ErrorAction Stop
} catch {
  Write-Error "--diagnostic --json did not print one JSON document: $($_.Exception.Message)"
  exit 1
}
if ([bool]$doc.ok -ne ($code -eq 0)) {
  Write-Error "the document says ok=$($doc.ok) (failed: $($doc.failed -join ', ')) but the exit code is $code"
  exit 1
}
$failures = @()
foreach ($entry in $expected) {
  $name, $want = $entry -split '=', 2
  $found = @($doc.checks | Where-Object { $_.name -eq $name })
  if ($found.Count -ne 1) {
    $failures += "$name appears $($found.Count) time(s)"
    continue
  }
  $got = ([string]$found[0].ok).ToLowerInvariant()
  if ($got -ne $want) {
    $failures += "$name is ok=$got, expected $want ($($found[0].detail))"
  }
}
foreach ($expiry in $expiries) {
  $found = @($doc.checks | Where-Object { $_.name -eq $expiry.Name })
  if ($found.Count -ne 1) {
    $failures += "$($expiry.Name) appears $($found.Count) time(s)"
    continue
  }
  if (-not ([string]$found[0].detail).Contains($expiry.NotAfter)) {
    $failures += "$($expiry.Name) does not name the expiry $($expiry.NotAfter): $($found[0].detail)"
  }
}
if ($failures.Count -gt 0) {
  Write-Error "--diagnostic --json: $($failures -join '; ')"
  exit 1
}
Write-Output "--diagnostic --json exited $code with every expected check"
