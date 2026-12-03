# Change the password the stub broker requires in generic MQTT broker mode
# (sc-139471): POST PASSWORD to /_control/generic-password. The broker drops
# every connection, so the agent logs in again at once with the password its
# configuration holds - refused unless PASSWORD is that one.
# Env: ENGINE_URL, PASSWORD.
$resp = Invoke-RestMethod -Method Post -Uri "$($env:ENGINE_URL)/_control/generic-password" -ContentType 'text/plain' -Body $env:PASSWORD -TimeoutSec 30
Write-Output "the stub broker's password changed; $($resp.dropped) connection(s) dropped"
