# Make the stub broker refuse the device's command subscription with the return
# code 0x80, as a broker whose access rules forbid the topic does, or grant it
# again (sc-149475): POST /_control/devices/{id}/refuse-commands. Refusing also
# drops the device's connection, so the agent has to subscribe anew; granting
# leaves it to the agent's own retry. Env: ENGINE_URL, DEVICE_ID, REFUSE
# (true or false).
$resp = Invoke-RestMethod -Method Post -Uri "$($env:ENGINE_URL)/_control/devices/$($env:DEVICE_ID)/refuse-commands?refuse=$($env:REFUSE)" -TimeoutSec 30
Write-Output "$($env:DEVICE_ID): command subscription refused: $($resp.refuse); $($resp.dropped) connection(s) dropped"
