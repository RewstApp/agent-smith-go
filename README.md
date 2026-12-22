# Agent Smith
[![Test](https://github.com/RewstApp/agent-smith-go/actions/workflows/test.yml/badge.svg)](https://github.com/RewstApp/agent-smith-go/actions/workflows/test.yml)
[![Coverage](https://github.com/RewstApp/agent-smith-go/actions/workflows/coverage.yml/badge.svg)](https://github.com/RewstApp/agent-smith-go/actions/workflows/coverage.yml)
[![Lint](https://github.com/RewstApp/agent-smith-go/actions/workflows/lint.yml/badge.svg)](https://github.com/RewstApp/agent-smith-go/actions/workflows/lint.yml)
[![CodeQL](https://github.com/RewstApp/agent-smith-go/actions/workflows/github-code-scanning/codeql/badge.svg)](https://github.com/RewstApp/agent-smith-go/actions/workflows/github-code-scanning/codeql)
[![Release](https://github.com/RewstApp/agent-smith-go/actions/workflows/release.yml/badge.svg)](https://github.com/RewstApp/agent-smith-go/actions/workflows/release.yml)

Rewst's lean, open-source command executor that fits right into your Rewst workflows. See [community corner](https://docs.rewst.help/documentation/agent-smith) for more details.

## Installation

Agent Smith runs as a system service on Windows, Linux, and macOS. Installation involves configuring the agent with your organization credentials and starting the service.

### Prerequisites

- A Rewst organization ID
- Configuration URL and secret from your Rewst platform (or your own endpoint, with your own Azure IoT Hub or MQTT broker: see "Connecting Agent Smith to your workflow or server"), or the configuration itself in a file (`--config-json`)
- Administrative/root privileges for service installation
- On macOS, macOS 13 Ventura or later. The release binaries are built with Go 1.27, which requires it, so a release built with it does not start on macOS 12; there, the `--update` helper the auto-updater launches is that release and exits before it stops anything, leaving the installed agent running the release it has. On Windows and Linux, the versions Go 1.27 supports: see Go's [minimum requirements](https://go.dev/wiki/MinimumRequirements)

### Basic Installation

1. Download the appropriate binary for your platform from the [releases page](https://github.com/RewstApp/agent-smith-go/releases)
2. Configure the agent with your organization credentials:

**Windows:**
```cmd
rewst_agent_config.win.exe --org-id YOUR_ORG_ID --config-url CONFIG_URL --config-secret CONFIG_SECRET
```

**Linux/macOS:**
```bash
./rewst_agent_config.linux.bin --org-id YOUR_ORG_ID --config-url CONFIG_URL --config-secret CONFIG_SECRET
# or
./rewst_agent_config.mac-os.bin --org-id YOUR_ORG_ID --config-url CONFIG_URL --config-secret CONFIG_SECRET
```

### Configuration Options

- `--config-json`: install from a configuration document in a file - the `{"configuration": {...}}` a config endpoint answers - instead of `--config-url` and `--config-secret`, which it cannot be combined with; `-` reads it from stdin. See step 1 of "Connecting Agent Smith to your workflow or server".
- `--logging-level`: Set logging verbosity (`info`, `warn`, `error`, `debug`)  
- `--syslog`: Also forward every log line to the system log (syslog on Linux/macOS, the Application event log on Windows). The log file is always written; see "Bounded, Non-Fatal Syslog Forwarding".
- `--disable-agent-postback`: Disable agent postback
- `--no-auto-updates`: Disable auto updates
- `--release-channel`: the auto-update channel, `stable` (default: full releases only) or `beta` (pre-releases too; see "Release channels" under "Verified, Version-Gated Auto-Updates"). On `--update` the saved channel is kept unless the flag is given.
- `--update-window`: the local time of day an auto-update may restart the agent, `HH:MM-HH:MM` (it may cross midnight, e.g. `22:00-04:00`); empty, the default, means any time. See "Auto-Update Maintenance Window". On `--update` the saved window is kept unless the flag is given, and `--update-window ""` clears it.
- `--mqtt-qos`: MQTT subscription QoS level (`0` = at-most-once, `1` = at-least-once). Defaults to `1` when omitted. Azure IoT Hub does not support QoS 2.
- `--health-report-interval-seconds`: how often a changed fleet-health object is re-published to the device twin (default `60`; see "Fleet Health in the Device Twin"), or, with your own MQTT broker, to `mqtt_reported_topic` (see "State and presence over the broker").
- `--command-heartbeat-seconds`: how often a running command's progress is published to the device twin (default `30`; see "Progress heartbeats for running commands"), or, like the health interval, to `mqtt_reported_topic`.
- `--update-verify-seconds`: how long a verified update - an auto-update, or `--update --verify-update` - waits for the new release to subscribe before it reinstalls the previous one (default `300`; see "Rolling back a failed update").
- `--verify-update` (`--update` only, not saved): wait for the updated agent to subscribe, reinstall the previous version and `config.json` when it does not, and exit `0` only once it has subscribed (`1` nothing changed, `3` rolled back, `4` the rollback failed). See "Verifying a manual update" under "Rolling back a failed update".
- `--postback-url`: an `https://` URL with one `{post_id}` the command results are posted to, e.g. `https://results.example.com/agent-smith/{post_id}`, instead of `https://{rewst_engine_host}/webhooks/custom/action/{post_id}` (see step 6, "The result postback"). On `--update` it changes only when given, and `--postback-url ""` restores the default.
- `--postback-ca-file`: a file of PEM certificates, at most 1 MiB, the result postback trusts on top of the system trust store, for a results server whose certificate a private CA issued (sc-143993; see "A results server behind a private CA" in step 6). Its certificates are saved in `config.json` as `postback_ca_pem`, so the file is not needed afterwards. On `--update` it changes only when given, and an empty file clears it.
- `--proxy-url`: an HTTP proxy every outbound connection goes through, e.g. `http://user:pass@proxy:3128` (default: `HTTPS_PROXY`/`HTTP_PROXY`/`NO_PROXY` from the environment; on `--update` an empty value removes a saved one; see "Connecting Through an Outbound Proxy").

Example with optional parameters:
```bash
./rewst_agent_config --org-id YOUR_ORG_ID --config-url CONFIG_URL --config-secret CONFIG_SECRET --logging-level info --syslog --disable-agent-postback --no-auto-updates --mqtt-qos 1
```

## Connecting Agent Smith to your workflow or server

The agent talks to two things you can provide yourself: a **config endpoint**
it calls once at install, and an **engine** it posts command results to
(with your own broker the results can go back over it instead). The
commands themselves arrive over an MQTT broker the config endpoint points the
agent at: Azure IoT Hub by default - the MQTT login, SAS token and topics are
IoT Hub's, and the agent dials the hub on 8883 and 443 only, 443 through your
proxy when one is set (see "Connecting Through an Outbound Proxy") - or,
since sc-139471, any MQTT 3.1.1 broker you run (see "Or: your own MQTT
broker"). Every
name and rule below is copied from the code (`internal/agent/host.go`, `internal/agent/device.go`,
`internal/agent/installation.go`, `cmd/agent_smith/config.go`,
`internal/interpreter/message.go`, `internal/interpreter/base_executor.go`,
`internal/interpreter/result.go` and `attemptPostback` in
`cmd/agent_smith/service.go`); where the agent is stricter or looser than
you would guess, the rule says so.

The names are Rewst's on every platform: the `x-rewst-secret` and
`x-rewst-agent-smith-version` headers, the `rewst_org_id` and
`rewst_engine_host` keys, the service (`RewstRemoteAgent_<org id>` on
Windows, `rewst_remote_agent_<org id>` on Linux,
`io.rewst.remote_agent_<org id>` on macOS) and the `RewstRemoteAgent` /
`rewst_remote_agent` directories keep those spellings whatever your server
is.

### Before you start: a hub and a device

With the Azure CLI and its IoT extension (`az extension add --name azure-iot`):

```bash
az iot hub create --resource-group YOUR_RG --name your-hub --sku F1 --partition-count 2   # free tier, one per subscription
az iot hub device-identity create --hub-name your-hub --device-id web-01-device
az iot hub device-identity show --hub-name your-hub --device-id web-01-device \
  --query authentication.symmetricKey.primaryKey -o tsv   # shared_access_key
az iot hub show --name your-hub --query properties.hostName -o tsv   # azure_iot_hub_host
```

Create **one device per host**. IoT Hub keeps one connection per device
identity: a second host configured with the same `device_id` disconnects the
first, and the two keep knocking each other off as each reconnects.

`YOUR_ORG_ID` below stands for a UUID you choose (`uuidgen`); it names the
installation's directories and service. It must be a UUID: install,
`--update` and `--uninstall` refuse anything else with `invalid org-id`.

### Or: your own MQTT broker

Instead of a hub, the config endpoint can point the agent at any MQTT 3.1.1
broker - Mosquitto, EMQX, HiveMQ, a cloud MQTT service - by answering with
`"broker": "mqtt"` (sc-139471):

```json
{
  "configuration": {
    "device_id": "web-01-device",
    "rewst_org_id": "YOUR_ORG_ID",
    "rewst_engine_host": "engine.your.server",
    "broker": "mqtt",
    "mqtt_broker_url": "tls://mqtt.your.server:8883",
    "mqtt_username": "web-01-device",
    "mqtt_password": "<the device's broker password>",
    "mqtt_ca_pem": "-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----\n",
    "mqtt_command_topic": "agents/{device_id}/commands"
  }
}
```

| Field | Meaning |
|---|---|
| `mqtt_broker_url` | required. `tls://host:8883` (`ssl://` and `mqtts://` too) or `wss://host:443/path`, which goes through the outbound proxy the way IoT Hub's WebSocket does; a URL without a port gets the scheme's default. `tcp://` and `ws://` are refused unless `mqtt_allow_insecure` is `true`, since the password and every command would cross the network in the clear |
| `mqtt_username`, `mqtt_password` | a login; set both or neither |
| `mqtt_client_cert_pem`, `mqtt_client_key_pem` | a client certificate and its key, PEM, for mutual TLS; set both or neither. One of the two credentials is required, and both may be set. The certificate may be followed by its intermediates. Its expiry is watched: see "Certificate expiry" below. The key goes in `mqtt_client_key_pem` alone: a private key in `mqtt_client_cert_pem` (a combined certificate-and-key file) is refused at install, see below |
| `mqtt_ca_pem` | PEM certificates trusted on top of the system store, for a broker whose certificate a private CA issued. The broker's alone: the HTTPS postback has its own, `postback_ca_pem` (step 6). Their expiry is watched too. Certificates only: a private key in it is refused at install, see below |
| `mqtt_command_topic` | the topic commands arrive on, default `agents/{device_id}/commands`; every `{device_id}` is replaced. Subscribed at `mqtt_qos` (default 1) |
| `mqtt_results_topic` | optional, no default: the topic each command's result is **published** to instead of being POSTed (step 6), e.g. `agents/{device_id}/results`; every `{device_id}` is replaced. With it set, `rewst_engine_host` is not required. See "Results over the broker" below |
| `mqtt_reported_topic` | the topic the agent keeps its **state** on, retained: version, release channel, fleet health and running commands; every `{device_id}` is replaced. Left out, the install writes the default, `agents/{device_id}/reported`. See "State and presence over the broker" below |
| `mqtt_status_topic` | the topic the agent keeps its **presence** on, retained: online or offline; every `{device_id}` is replaced. Left out, the install writes the default, `agents/{device_id}/status`. Same section |
| `mqtt_desired_topic` | the topic the agent reads its **runtime settings** from, as one retained document; every `{device_id}` is replaced. Left out, the install writes the default, `agents/{device_id}/desired`. See "Runtime settings over the broker" below |
| `mqtt_allow_insecure` | `true` permits `tcp://` and `ws://` |

The client id is `device_id`, so give every host its own, as with IoT Hub.
`mqtt_password` and `mqtt_client_key_pem` are credentials: masked like
`shared_access_key` in the install's configuration line, in `--diagnostic`
and in the support bundle, as is a `user:password@` in `mqtt_broker_url`.

`mqtt_ca_pem` and `mqtt_client_cert_pem` are certificates, not credentials,
so they are shown as they are in all three places, and a private key must
never be in either (sc-151164). The TLS connection would not notice one: it
skips any PEM block that is not a certificate, so a CA bundle with the CA's
key appended, or a combined certificate-and-key file, would connect while the
key went into the install's log and the support bundle. So:

- **Install refuses it**, whatever `broker` says, before anything is logged
  or saved: `invalid configuration: mqtt_ca_pem holds a private key: give
  only the CA's certificate`, or `mqtt_client_cert_pem holds a private key:
  give only the certificate here, and the key in mqtt_client_key_pem` (both,
  on two lines, when both hold one). No flag sets either field, so `--update`
  leaves them as they are. `TestInstall/RefusesAPrivateKeyInABrokerCertificateField`
  in `test/e2e` proves it with the real binary on every platform: the refusal
  after one request, no part of the key printed, no service and no files left.
- **A saved one keeps working.** A `config.json` written before the refusal,
  or edited by hand, still connects: refusing it would take a working agent
  offline. The service logs one Error at start (`A certificate setting holds a
  private key; the agent goes on using it as it is, but take the key out of it
  (install again, or edit config.json)`, with the refusal above as `error`);
  remove the key at the next install.
- **It is withheld meanwhile**: the install's configuration line shows the
  field as `***`, and so does the support bundle's `config.json`, which also
  scrubs the key from every other entry the way it scrubs a credential.

**What stays the same:** a command is a message published to the command
topic with the step 5 body as its payload, at QoS 1 for the delivery
guarantee; the journal written before the PUBACK, the bounded MQTT waits,
the reconnect backoff, the HTTPS postback of step 6 and the spool are the
ones IoT Hub uses. Only the postback can change: with `mqtt_results_topic`
the results come back over the broker too (below).

**What only IoT Hub provides is skipped**, named once in an Info line when
the agent first connects (`Connected to a generic MQTT broker; IoT Hub
features are skipped`): the SAS token renewal. What the device twin carries
on IoT Hub travels on plain topics instead (below): its reported properties
on `mqtt_reported_topic`, and its desired ones, the runtime settings, on
`mqtt_desired_topic`. With one of those or `mqtt_status_topic` off, the line
names it too. `health.json` is written either way, so `--diagnostic` and the
bundle show the agent's state.

A Mosquitto broker for it:

```
# mosquitto.conf
listener 8883
cafile   /etc/mosquitto/ca.pem
certfile /etc/mosquitto/server.pem
keyfile  /etc/mosquitto/server.key
allow_anonymous false
password_file /etc/mosquitto/passwd
acl_file /etc/mosquitto/acl
```

```
# /etc/mosquitto/acl: the sender writes every device's commands and settings
# and reads every device's results, state and presence; each device reads only
# its own commands and settings and writes only its own other topics (%c is
# the client id, the device_id)
user rewst-sender
topic write agents/+/commands
topic write agents/+/desired
topic read agents/+/results
topic read agents/+/reported
topic read agents/+/status

pattern read agents/%c/commands
pattern read agents/%c/desired
pattern write agents/%c/results
pattern write agents/%c/reported
pattern write agents/%c/status
```

The two `results` lines are for `mqtt_results_topic`, and the `reported` and
`status` ones for the agent's state and presence (both below). `reported`
holds the last line each running command printed, so give it to the readers
you would give the results to. The `desired` lines are for the runtime
settings (below): give writing there only to who may send commands, since it
can point the agent at another proxy or stop its updates.

Create the logins - `-c` creates the file, so use it for the first one only -
and reload Mosquitto:

```bash
mosquitto_passwd -c /etc/mosquitto/passwd rewst-sender
mosquitto_passwd /etc/mosquitto/passwd web-01-device
```

Then send a command:

```bash
mosquitto_pub -h mqtt.your.server -p 8883 --cafile ca.pem -u rewst-sender -P '...' -q 1 \
  -t agents/web-01-device/commands -m '{"post_id": "my-run-42", "commands": "<base64>"}'
```

**If no command arrives**, check the broker's access rules first. A broker
that refuses the agent's subscription to `mqtt_command_topic` shows as an
Error (sc-149475), and the agent disconnects and tries again, after about two
seconds at first and up to 64:

```
Failed to subscribe: topic=agents/web-01-device/commands error="the broker refused the subscription; check its access rules"
```

Its presence (below) then says `subscription_refused`, and it subscribes by
itself once the broker allows it. Mosquitto's ACL file refuses nothing: it
accepts the subscription and delivers no message, so without the `pattern
read agents/%c/commands` line the agent logs `Subscribed to messages` and
says it is online, and cannot know better.

#### Results over the broker

With `"mqtt_results_topic": "agents/{device_id}/results"` in the
configuration (sc-143991), the agent **publishes** each result to that topic
instead of POSTing it to step 6's URL, so your broker is the only server you
run: no HTTPS receiver, and no certificate for one (`mqtt_ca_pem` already
covers the broker; a `postback_ca_pem` in the configuration is checked and
saved, and not used). The message is an envelope around the body step 6
describes, which is carried byte for byte:

```json
{"post_id": "my-run-42", "result": {"error": "", "output": "hello world\n"}}
```

The post id travels in the message, not the topic: it may hold `/`, `+` or
`#`. Every result goes this way - a command's, an `interrupted` report after
a restart, a `cancelled before it started`, and a cancel request's own
answer. `disable_agent_postback` still turns them off on Windows.

| What happens | The agent |
|---|---|
| the broker answers the QoS 1 `PUBLISH` with a `PUBACK` within 10 s | delivered |
| no connection (a result that finishes while the agent reconnects), a publish error, or no `PUBACK` in 10 s | retried on the postback backoff (`postback_max_attempts`), then spooled to disk and published by the flush after the next subscribe - the row step 6 gives an engine that does not answer |

MQTT 3.1.1 has no way to refuse a message, so there is no "final" or
"throttled" row: a spooled result waits until the broker takes it or the
spool's age and size bounds discard it (see "Command Result Delivery"),
and its attempt count never moves. Delivery is at least once, like the
postback's: a result whose `PUBACK` was lost is published again, so key on
`post_id`. Messages are published with retain off, so a reader must be
subscribed (or hold a persistent session) to receive them.

The rules, checked at install (`--config-json` included) and at service
start:

- `"broker": "mqtt"` is required; with IoT Hub the field is refused.
- `postback_url` beside it is refused (`set one`): both say where results
  go. An `--update --postback-url` that adds one later wins, and the service
  ignores the topic with one Error.
- The topic, once `{device_id}` is replaced, must be one a client may
  publish to: no `+` or `#`, no NUL, at most 65535 bytes.
- It must not be a topic `mqtt_command_topic` receives (the default
  `agents/{device_id}/commands` and the suggested `.../results` are apart;
  a command filter of `agents/{device_id}/#` would take in the results):
  the agent would read each result as a command, answer it, and read that
  answer, without end.

A saved value that breaks a rule is ignored at service start with one
Error (`Ignoring the configured mqtt_results_topic; posting results over
HTTPS`), and results go to `postback_url` or `rewst_engine_host`. A valid
one is named once: `Command results are published to the broker:
topic=agents/web-01-device/results qos=1`. Each delivery logs `Publishing
result` with the topic where an HTTPS postback logs its URL.
`--diagnostic`'s engine check gives way to one advisory line,
`engine.results_topic` (`Results go to the broker topic ...`), and the
spool's size: the broker check already covers the path, and the
diagnostic never publishes.

Read the results with any subscriber, for example:

```bash
mosquitto_sub -h mqtt.your.server -p 8883 --cafile ca.pem -u rewst-sender -P '...' -q 1 \
  -t 'agents/+/results' -v
```

**Proven end to end by** `hermetic-results-topic`: the agent installs with
`mqtt_results_topic` and no `rewst_engine_host`; a command's result arrives
on the topic at QoS 1 in its envelope and the stand-in engine receives no
postback; then the device is dropped from the broker while a command runs,
its result is spooled, and once the device is back the flush publishes it.
Last, the broker refuses the command subscription: the agent logs it, its
presence says `subscription_refused`, it tries again without ever claiming to
be subscribed, and it runs a command once the broker grants the subscription.
Since sc-151163 the broker then refuses the device's new connections while
keeping its current one, and a `worker_count` set on the desired topic ends
that connection: the presence says `reconfiguring` while the agent cannot
connect, and online again once the broker readmits it.

#### State and presence over the broker

On IoT Hub the device twin says what the agent is doing, and the hub says
whether it is connected. Your own broker gets both from two **retained**
messages per device (sc-143992), so a subscriber has the current one the
moment it subscribes and needs no database of its own:

| Topic | Holds |
|---|---|
| `mqtt_reported_topic`, default `agents/{device_id}/reported` | the agent's state: what the twin's reported properties carry on IoT Hub |
| `mqtt_status_topic`, default `agents/{device_id}/status` | the agent's presence: online, stopped or lost |

**The state** is one JSON document in the twin's shape, published at QoS 1:

```json
{
  "agent_version": "v1.15.0",
  "release_channel": "stable",
  "health": { "uptime_seconds": 86400, "journal": { "pending": 0 }, "...": "..." },
  "commands": { "in_flight": [ { "post_id": "my-run-42", "elapsed_seconds": 30, "last_output_line": "50%", "...": "..." } ] },
  "settings_ack": { "logging_level": { "value": "debug", "status": "applied", "desired_version": 7, "detail": "" } }
}
```

`health` is described in "Fleet Health in the Device Twin" and
`commands.in_flight` in "Progress heartbeats for running commands"; every
field means the same here. `settings_ack` is there once the agent has read
runtime settings (next section). A twin merges what it is sent, a retained message
is replaced, so each publish is the **whole** document. It is published when
the twin would be updated: after each subscribe, when the health changed
(checked every `--health-report-interval-seconds`, 60 by default), every
`--command-heartbeat-seconds` (30) while a command runs, as soon as the last
one finishes, and when runtime settings were read. A publish the broker does
not acknowledge within 10 s is logged once (`Failed to publish the agent's
state`), tried again at the next of those, and never holds up a command.

**The presence** is one of five messages, also at QoS 1:

| Message | Means |
|---|---|
| `{"online": true, "since": "2026-12-15T10:00:00Z", "agent_version": "v1.15.0"}` | subscribed to its commands since then; published after each subscribe |
| `{"online": false, "reason": "stopped"}` | the service was stopped: by an operator, a shutdown, an update or an uninstall |
| `{"online": false, "reason": "subscription_refused"}` | the agent is running and reached the broker, which refused its subscription to `mqtt_command_topic`, so no command can reach it; it keeps trying (sc-149475) |
| `{"online": false, "reason": "reconfiguring"}` | the agent ended its connection to apply a new `worker_count` or `proxy_url` from `mqtt_desired_topic` and is connecting again; it says online once that connection subscribes, and keeps saying this while it cannot connect (sc-151163) |
| `{"online": false}` | the connection was lost: the agent's MQTT **last will**, which the broker itself publishes when the connection ends without a goodbye - a crash, a power cut, a network gone |

A broker notices a silent loss by the missed keepalive: the agent's is 30 s,
so `online` turns `false` within about 45 s of the network going. A
subscriber should act on `online` and treat `reason` as detail. `online:
true` says the agent is connected, not that it is idle or healthy; that is in
the state's `health`.

Watch a fleet with:

```bash
mosquitto_sub -h mqtt.your.server -p 8883 --cafile ca.pem -u rewst-sender -P '...' -q 1 \
  -t 'agents/+/status' -t 'agents/+/reported' -v
```

Retained messages outlive the agent. After uninstalling one for good, clear
its topics with an empty retained message (`mosquitto_pub ... -r -n -t
agents/web-01-device/status`, and the same for `reported`), or it stays in
the list as stopped.

**Let the device publish there before you install.** MQTT 3.1.1 lets a broker
answer a publish its access rules forbid by acknowledging and dropping it, as
Mosquitto does, or by **closing the connection**, and some refuse the login
over a last will they do not allow: the agent then reconnects in a loop.
AWS IoT Core, for one, needs `iot:Publish` and `iot:RetainPublish` on both
topics and the `LastWill` connect attribute in the device's policy.

**Size.** The state grows by about 450 bytes per running command, up to
1.8 KB when its last output line (256 bytes at most) is all characters JSON
has to escape, plus up to 4 KB for the settings' acknowledgements: under
24 KB for the default 10 workers, and at
`--worker-count 256` about 120 KB of ordinary output or 450 KB at worst (with
UUID post ids; a longer `post_id` adds its own length). Mosquitto
(2,000,000 bytes since 2.1) and EMQX (1 MB) take that by default; AWS IoT
Core's fixed 128 KB does not, so keep `--worker-count` at 30 or less there
(that leaves room for a reconnect, when the previous connection's workers can
still be finishing commands beside the new ones). A broker can disconnect a
client that sends more than it takes.

The rules, checked at install (`--config-json` included) and at service
start, for both topics and for `mqtt_desired_topic` (next section):

- `"broker": "mqtt"` is required; with IoT Hub the fields are refused.
- Once `{device_id}` is replaced it must be one topic, not a filter: no `+`
  or `#`, no NUL, at most 65535 bytes.
- It must not be a topic `mqtt_command_topic` receives: the agent would read
  its own state, or its settings, as a command.
- The state, the presence, the settings and the results each need a topic of
  their own.

A default that breaks one of these against the topics you did set - with a
command topic of `agents/{device_id}/#`, say - does not fail the install: it
is left off with a Warn (`A default topic does not fit this configuration and
is left off`). A saved value that breaks one is ignored at service start with
one Error (`Ignoring the configured mqtt_reported_topic`,
`mqtt_status_topic` or `mqtt_desired_topic`), and that topic is off. A valid
one is named once: `The agent's state is published to the broker, retained:
topic=agents/web-01-device/reported qos=1`.

**Agents that are already installed.** The defaults are written into
`config.json` by the install, and the service uses only what it finds there.
An agent installed on your broker before these fields existed therefore
publishes and subscribes to nothing new when it updates itself - it cannot be
disconnected over access rules nobody has changed yet - and starts once you
reinstall it. For the same reason an empty `mqtt_reported_topic`,
`mqtt_status_topic` or `mqtt_desired_topic` in `config.json` (then restart
the service) turns that topic off, until the next install fills it in.

#### Runtime settings over the broker

On IoT Hub the device twin's desired properties change an agent's settings
without touching the endpoint. On your own broker one **retained** document on
`mqtt_desired_topic` does the same (sc-143995), with the same settings, rules
and effects; the table in "Runtime Settings from the Device Twin" lists them.

```bash
mosquitto_pub -h mqtt.your.server -p 8883 --cafile ca.pem -u rewst-sender -P '...' -q 1 -r \
  -t agents/web-01-device/desired \
  -m '{"$version": 7, "logging_level": "debug", "command_timeout_seconds": 300, "worker_count": 0}'
```

Publish it **retained** (`-r`): the broker then hands it to the agent on every
connection, so a change made while a machine was off applies when it comes
back. Without `-r` only an agent connected at that moment gets it.

**The document is the whole set of settings, every time.** This is the
difference from the twin, where you send one property and the hub merges it:

- A setting the document names is validated, applied and written to
  `config.json`.
- A setting an earlier document named and this one does not is `cleared`: no
  longer asked for, but **the value in effect stays**. To go back to a
  default, name the setting with that value. An empty retained message
  (`mosquitto_pub ... -r -n`), which removes the document, clears them all.
- `$version` is optional, a whole number. If you use it, raise it on every
  change: a document with a lower one than the agent has applied is ignored
  with a Warn, one with the same or none is applied. The agent remembers the
  number until its service restarts, after which the retained document
  applies whatever its version.
- The document wins over the flags: a value set with `--update` lasts until
  the agent connects and reads the document again.
- At most 32 KB, as on IoT Hub.

**The answer is in the state**, under `settings_ack` on
`mqtt_reported_topic`, in the twin's shape and within about a second:

```json
"settings_ack": {
  "logging_level":           { "value": "debug", "status": "applied",  "desired_version": 7, "detail": "" },
  "command_timeout_seconds": { "value": 300,     "status": "applied",  "desired_version": 7, "detail": "" },
  "worker_count":            { "value": 10,      "status": "rejected", "desired_version": 7,
                               "detail": "invalid worker-count: must be a positive integer" }
}
```

`applied`, `rejected`, `unsupported`, `cleared` and `reverted` mean what they
do on the twin, and `value` is always the one in effect. `desired_version` is the
document's `$version`, 0 without one. A `proxy_url` shows its password
masked; the retained document you published holds it in full, for whoever may
read that topic. The acknowledgements are kept in memory, so the state
carries none for about a second after the service starts, and a setting
removed while it was stopped is not listed as cleared. A publish the broker
did not acknowledge is repeated with the next report. With
`mqtt_reported_topic` off the settings still apply, and only the agent's log
and its `health.json` say so.

A document that cannot be used at all - not a JSON object, a `$version` that
is not a whole number, over 32 KB - changes nothing. It is one Error in the
log and an entry of its own, beside the acknowledgements of the settings still
in effect; a document with an older `$version` gets the same entry:

```json
"$document": { "value": null, "status": "rejected", "desired_version": 0,
               "detail": "the desired properties are not a JSON object: unexpected end of JSON input" }
```

**If nothing is acknowledged**, check the broker's access rules. The agent
logs `Subscribed to runtime settings` when the broker accepts the
subscription, and a Warn (`Runtime settings from the broker are unavailable`)
when it refuses it, trying again every health interval. Mosquitto's ACL file
accepts a subscription it will deliver nothing on, so a missing `pattern read
agents/%c/desired` shows as neither. AWS IoT Core needs `iot:Subscribe` and
`iot:Receive` for the topic. Commands do not depend on any of this: without a
document the agent runs on its `config.json`.

The topic follows the rules listed in "State and presence over the broker",
and an agent installed before the field existed starts reading it once you
reinstall it.

**Switching an installed agent, or changing its broker settings:** they come
only from the config endpoint, at install. `--update` keeps them as they
are (it has no flags for them), and the runtime settings document cannot
change them. Run the install again against your endpoint to
move an agent from IoT Hub to your broker, or to give it a new URL,
password, certificate or topic; the reinstall replaces `config.json` and
restarts the service.

`--diagnostic` dials the broker the way the agent does - TLS checked against
the system store and `mqtt_ca_pem`, with the client certificate, through the
proxy for `wss://` - and reports it as `hub.broker`, with `hub.transport`
naming the transport; IoT Hub's 8883 and 443 probes are not run. Before the
dial it reports the expiry of the client certificate and `mqtt_ca_pem` as
`hub.broker_certificates` (see "Certificate expiry" below).

**Proven end to end by** `hermetic-generic-broker`: the stub broker plays a
generic broker that checks a username and password and delivers on
`hermetic/{device_id}/commands`; the agent installs from a configuration
with no IoT Hub fields at all, runs a command with its postback asserted,
logs the refusal (`bad user name or password`) when the broker's password
changes under it, logs in again once it is restored, and never writes the
password to its log. The same run reads the retained messages on the default
topics: the version, the health and a running command's progress in the
state, and a presence that says online, offline from the last will when the
password change cuts the connection, online again, and stopped after the
service is. It also sets runtime settings on the default topic: two valid
ones are `applied` and an invalid worker count `rejected` in the state, the
next document leaves that one out and it is `cleared`, and after a restart
the same retained document is read again and changes nothing, with the values
in `config.json`. And it checks the expiry of the stub's CA (next section).

#### Certificate expiry

A client certificate or a private CA that has expired fails every TLS
handshake that needs it, and an agent that cannot reach its broker cannot
receive the command that would replace it: the only fix is to run the install
again on the host (see "Switching an installed agent" above). mTLS client
certificates are often issued for 90 days or less. So the agent reads the
dates of the certificates in its configuration when the service starts
(sc-143994) and warns **30 days** before one expires. The threshold is fixed.

What is checked, by role - with `"broker": "mqtt"` only, since IoT Hub's SAS
login holds no certificate, except the last row:

| Role | Certificates |
|---|---|
| `client` | the first certificate in `mqtt_client_cert_pem`, the one the agent logs in with |
| `client_intermediate` | each certificate after it in `mqtt_client_cert_pem`: they are sent with it on every handshake, and a broker that builds the chain through one refuses the login once it has expired |
| `broker_ca` | each certificate in `mqtt_ca_pem` |
| `postback_ca` | each certificate in `postback_ca_pem` (step 6), **on either broker**, while results are posted over HTTPS; not with `mqtt_results_topic`, which posts nothing |

The system trust store is not checked: the operating system renews it. A
value the agent cannot use is not checked either: it is already an Error of
its own (`Failed to create client options` for the broker's, `Ignoring the
configured postback_ca_pem` for the postback's).

**The log** names each certificate that needs attention, at start - before
the first connection - and again once a day for as long as it does:

```
2026-12-17T12:00:00.000Z [WARN]  agent_smith: client certificate CN=web-01-device expires 2027-01-16T10:00:00Z (in 29 days): field=mqtt_client_cert_pem not_after=2027-01-16T10:00:00Z rotate="run the install again with the new certificate"
2027-01-18T12:00:00.000Z [ERROR] agent_smith: broker CA certificate CN=Fleet CA expired 2027-01-16T10:00:00Z (2 days ago): field=mqtt_ca_pem not_after=2027-01-16T10:00:00Z rotate="run the install again with the new certificate"
```

| Line | When |
|---|---|
| Warn `expires <not_after> (in N days)` | 30 days or fewer are left; N is whole days, rounded down, and `less than a day` on the last one |
| Warn `is not valid until <not_before>; check the system clock` | the certificate's validity has not begun by the host's clock. A TLS check refuses it until then, as it refuses an expired one, but there is nothing to replace |
| Warn `expired <not_after> (N days ago); <field> holds another that is still valid` | a CA has expired beside another in the same field (`mqtt_ca_pem` or `postback_ca_pem`) that is valid: what a CA rotation leaves in a bundle. The TLS check passes over an expired CA and builds the chain through the valid one, so nothing fails; remove it at the next install |
| Error `expired <not_after> (N days ago)` | it has expired and nothing takes its place: the client certificate or an intermediate, which are presented as they are, or a CA field with no valid certificate left |

`not_after` is the certificate's expiry in UTC. A certificate that reaches
the threshold or expires while the service runs is logged within the hour,
without waiting for the day to pass. A reconnect never repeats a line, and the
day is measured on the wall clock, which a host's sleep does not stop. For the
postback's CA, `rotate` says `run --update --postback-ca-file with the new
CA`; an expired postback CA stops results reaching your server, not commands
reaching the agent.

**Elsewhere:** the health object's `certificates` list, in the state on
`mqtt_reported_topic` (or IoT Hub's twin, for `postback_ca_pem`) and in
`health.json` (see "Fleet Health in the Device Twin"); `--diagnostic`'s
`hub.broker_certificates` and `engine.postback_ca_expiry` checks, which fail
once a certificate has expired with nothing to take its place, and the Fleet
Health line `certificates: 2, the earliest: client certificate CN=web-01-device
expires ...` (see "Scripting the diagnostic"); and the support bundle, which
carries both.

**Replacing a certificate:** issue the new one before the old one expires and
run the install again against your endpoint with it; `--update` keeps the
broker settings as they are. A postback CA can be replaced with `--update
--postback-ca-file` instead. To move to a new CA without a moment where the
agent and the broker disagree, give `mqtt_ca_pem` both the old and the new
CA, move the broker's certificate to the new one, and drop the old CA at a
later install: the agent warns about the old one once it expires and keeps
connecting through the new one.

**Proven end to end by** `hermetic-generic-broker`: the stub broker's CA is
the configuration's `mqtt_ca_pem`, and `--diagnostic --json` reports
`hub.broker_certificates` passing with that CA's expiry date, read from the
CA file - with or without the warning, since the stub mints its CA for 30
days - while the retained state lists it as `broker_ca`.

### 1. Install against your endpoint

```bash
sudo ./rewst_agent_config.linux.bin --org-id YOUR_ORG_ID --config-url https://your.server/configure --config-secret YOUR_SECRET
```

The agent `POST`s to `--config-url`, saves the configuration it gets back,
registers itself as a service and starts. A `408`, `429`, `5xx`, a `404`
whose body says `Workflow was not found`, or no answer at all is retried on
a jittered backoff, three attempts in total; any other non-2xx fails the
install with the status and a body excerpt (see "Retrying the Config
Fetch"). On a host that already has the agent, the new configuration is
written before the old service is stopped, so get the endpoint right
before reinstalling over a working agent: an install that aborts after
that point restarts the old binary on the new configuration.

**Or without an endpoint (sc-139473).** If you already hold the values - an
RMM script that has the device's id and key, say - skip the endpoint and
hand the agent the document it would have answered with:

```bash
sudo ./rewst_agent_config.linux.bin --org-id YOUR_ORG_ID --config-json agent-config.json
# or from stdin, so the key never touches the disk before the agent's own owner-only config.json:
produce-config | sudo ./rewst_agent_config.linux.bin --org-id YOUR_ORG_ID --config-json -
```

The file is step 3's response document, `{"configuration": {...}}`, and it
goes through the same code as a fetched one: the same required fields and
error messages, unknown keys dropped, the install flags applied over it with
the same precedence, and the same 10 MiB bound. The install log names the
source (`Read configuration: source="file agent-config.json"`, or
`source=stdin`) and logs the configuration only with its secrets masked.
`--config-json` cannot be combined with `--config-url` or `--config-secret`,
and nothing is retried: a missing, unreadable or oversized file fails the
install at once. `--update` is unchanged; it never fetches.

The installed agent updates itself from this repository's GitHub releases
(`release_channel` picks stable or beta). If you run a build of your own,
install it with `--no-auto-updates`, and do not set `disable_auto_updates`
to `false` in the device twin (or your broker's settings document), which
turns the updater back on: otherwise any
official release with a higher version replaces it at the next update check,
and a build without a version stamp is `v0.0.0`, so every release outranks
it.

### 2. The config request

| | |
|---|---|
| Method | `POST` |
| `Content-Type` | `application/json` |
| `x-rewst-secret` | the `--config-secret` value |
| `x-rewst-agent-smith-version` | the agent's version as `MAJOR.MINOR.PATCH` (`1.8.0`; a pre-release suffix is dropped). The body's `agent_version` below carries the full tag (`v1.8.0`) |

The body is the host's description, exactly as the agent builds it:

```json
{
  "agent_version": "v1.8.0",
  "agent_executable_path": "/usr/local/bin/rewst_remote_agent/YOUR_ORG_ID/agent_smith.linux.bin",
  "service_executable_path": "/usr/local/bin/rewst_remote_agent/YOUR_ORG_ID/agent_smith.linux.bin",
  "hostname": "web-01",
  "mac_address": "001122334455",
  "operating_system": "ubuntu",
  "cpu_model": "Intel(R) Xeon(R) CPU",
  "ram_gb": "16",
  "ad_domain": null,
  "is_ad_domain_controller": false,
  "is_entra_connect_server": false,
  "entra_domain": null,
  "org_id": "YOUR_ORG_ID"
}
```

- `hostname` is lowercased. `mac_address` has no separators and is never
  `null`: a host with no hardware address fails the install before the
  request is sent. `operating_system` is the bare platform name
  (`ubuntu`, `darwin`, the Windows product name), with no version.
- `ad_domain`, `is_ad_domain_controller`, `is_entra_connect_server` and
  `entra_domain` are queried on Windows only; on Linux and macOS they are
  always `null` / `false`, whatever the host is joined to.

### 3. The config response

Answer `200` with the configuration under one key:

```json
{
  "configuration": {
    "device_id": "web-01-device",
    "rewst_org_id": "YOUR_ORG_ID",
    "rewst_engine_host": "engine.your.server",
    "shared_access_key": "<the device's IoT Hub shared access key, base64>",
    "azure_iot_hub_host": "your-hub.azure-devices.net"
  }
}
```

| Field | Checked at install | Meaning |
|---|---|---|
| `device_id` | required | the device identity the agent connects as (IoT Hub's, or a generic broker's client id) |
| `rewst_engine_host` | required unless `postback_url` or `mqtt_results_topic` is set | the host the agent posts results to (step 6): a bare host name, optionally with a port (`engine.your.server:8443`), no scheme or path |
| `postback_url` | checked when set | an `https://` template with one `{post_id}` the results are posted to instead (step 6, sc-139472); `--postback-url` at install wins over the endpoint's value |
| `postback_ca_pem` | checked when set | PEM certificates the postback trusts on top of the host's system trust store, for a results server whose certificate a private CA issued (step 6, sc-143993); `--postback-ca-file` at install wins over the endpoint's value. Refused when no certificate in it can be read, or when it holds a private key |
| `mqtt_ca_pem`, `mqtt_client_cert_pem` | checked when set | with `"broker": "mqtt"`, the broker's private CA and the agent's client certificate, PEM (see "Or: your own MQTT broker"). Refused, whatever the broker, when either holds a private key (sc-151164): the key belongs in `mqtt_client_key_pem` alone |
| `mqtt_results_topic` | checked when set | with `"broker": "mqtt"`, the topic results are published to instead of posted (sc-143991); refused with IoT Hub, beside `postback_url`, with a wildcard, or on a topic the command subscription receives. See "Results over the broker" |
| `mqtt_reported_topic`, `mqtt_status_topic` | checked when set | with `"broker": "mqtt"`, the topics the agent keeps its state and its presence on, retained (sc-143992); left out, the install saves `agents/{device_id}/reported` and `agents/{device_id}/status`. Refused with IoT Hub, with a wildcard, on a topic the command subscription receives, or when two of the state, presence and results topics are the same. See "State and presence over the broker" |
| `mqtt_desired_topic` | checked when set | with `"broker": "mqtt"`, the topic the agent reads its runtime settings from, one retained document (sc-143995); left out, the install saves `agents/{device_id}/desired`. Refused by the same rules, and on any topic the agent publishes to. See "Runtime settings over the broker" |
| `shared_access_key` | required for IoT Hub | the device's IoT Hub shared access key (base64; a malformed key passes the install and fails when the service starts) |
| `azure_iot_hub_host` | required for IoT Hub | the IoT Hub host name |
| `rewst_org_id` | not checked | **must equal `--org-id`**: it is never validated or compared, but the running service derives the scripts and updates directories, the `get_installation` answer and the `--update` helper's `--org-id` from it, so a mismatch splits the installation across two org ids and the agent never updates |
| `plugins` | no | `[{"name": "...", "executable_path": "..."}]` notification plugins; paths are not validated, a plugin that cannot launch is a Warn |
| `mqtt_qos` | no | `0` or `1`, kept unless `--mqtt-qos` was given; `2` passes the install and fails when the service starts |
| `broker` | checked | empty or `"azure_iot_hub"` for IoT Hub; `"mqtt"` for your own broker, which then needs the `mqtt_*` fields in "Or: your own MQTT broker" instead of `shared_access_key` and `azure_iot_hub_host`; anything else is refused (a configuration an older install saved with another value keeps connecting to IoT Hub) |
| `logging_level`, `syslog`, `disable_agent_postback`, `disable_auto_updates`, `github_token`, `proxy_url`, `release_channel`, `update_window`, `log_compress` and the tuning keys (`command_timeout_seconds`, `worker_count`, `max_output_bytes`, `postback_*`, `log_max_*`, `health_report_interval_seconds`, `command_heartbeat_seconds`, `mqtt_*_timeout_seconds`, `sas_token_lifetime_hours`, `message_queue_size`) | no | **not taken from the endpoint**: at install they are written from the install flags (a tuning key with no flag is left unset, so its documented default applies). Set them with the flags or with `--update`; of these, only `logging_level`, `command_timeout_seconds`, `worker_count`, `max_output_bytes`, `postback_max_attempts`, `postback_base_retry_backoff_seconds`, `disable_auto_updates`, `release_channel`, `update_window`, `log_compress`, `syslog`, `proxy_url`, `log_max_*`, `health_report_interval_seconds` and `command_heartbeat_seconds` can later be changed through the device twin, or on your own broker through the document on `mqtt_desired_topic` |

A `200` whose configuration lacks a required value - the four above for IoT
Hub; `device_id`, `rewst_engine_host` (unless `mqtt_results_topic` is set),
`mqtt_broker_url` and a credential for your own broker (what the Rewst
endpoint answers when its token has
expired has none of them) - is refused at once with `invalid configuration:
missing required field: <the first missing one>` (or the generic broker
rule it breaks) and no retry. The body is read through a 10 MiB ceiling. Any key not
in the table is discarded: the response is decoded into the agent's typed
configuration and only that is saved as `config.json`.

### 4. After install

The service connects to `azure_iot_hub_host` as `device_id` with
`shared_access_key`: MQTT over TLS on 8883 first, falling back to MQTT over
WebSocket on 443 when 8883 is blocked; through a proxy the WebSocket is
tried first (see "Connecting Through an Outbound Proxy"). It subscribes to
`devices/{device_id}/messages/devicebound/#`. With `"broker": "mqtt"` it
connects to `mqtt_broker_url` with the configured credential and subscribes
to the command topic instead (see "Or: your own MQTT broker"). Your
endpoint's job ends at handing out those values; from here the broker
carries the commands and the engine receives the results - or, with
`mqtt_results_topic`, the broker carries the results back too (see
"Results over the broker"). See "How It Works" and "Message Delivery
Guarantee" for the delivery semantics.

### 5. Command messages (cloud-to-device)

Send a JSON document as the C2D message body:

```json
{"post_id": "my-run-42", "commands": "<base64 of the UTF-16LE script>"}
```

| Key | Type | Meaning |
|---|---|---|
| `post_id` | string | **unique per message and URL-path-safe.** It keys the agent's command journal with a one-hour tombstone, so a second message reusing a `post_id` within an hour is acknowledged and never executed, with no postback. It is spliced into the postback URL unescaped (step 6): a `%` not followed by two hex digits makes the result undeliverable and it is dropped, `?` and `#` cut the path. An empty `post_id` runs the command and discards the result |
| `commands` | string | the script encoded UTF-16LE **without a byte-order mark**, then base64. The agent decodes it and writes it to a file it runs (`-File` for PowerShell, `bash <file>` otherwise): a BOM becomes a stray character at the top of the script, a `#!` line is ignored, and plain base64 of UTF-8 (or any text that happens to be valid base64, such as `hostname`) runs as garbage |
| `interpreter_override` | string | `"pwsh"` (case-insensitive) runs the script with PowerShell 7; anything else selects the default: Bash on Linux and macOS, Windows PowerShell (`powershell.exe`) on Windows. A JSON `true`/`false` is accepted but neither selects `pwsh` |
| `get_installation` | bool | `true` asks for the installation description instead (below); when `commands` is also present, the command wins |
| `cancel` | string | the `post_id` of a command to stop (below). A message with `cancel` is a cancel request and nothing else: `commands` and `get_installation` beside it are ignored |
| `type`, `content` | string | accepted and ignored |

The types are strict: a body that does not parse into these types
(`"post_id": 42`, `"get_installation": "true"`) is logged, acknowledged
and discarded, with no postback.

Encoding `commands` (all three forms produce no BOM):

```powershell
[Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes('echo "hello world"'))
```

```python
base64.b64encode('echo "hello world"'.encode("utf-16-le")).decode()
```

```bash
printf '%s' 'echo "hello world"' | iconv -f UTF-8 -t UTF-16LE | base64 | tr -d '\n'
```

Sending one from the Azure CLI:

```bash
az iot device c2d-message send --hub-name your-hub --device-id web-01-device \
  --data '{"post_id": "my-run-42", "commands": "ZQBjAGgAbwAgACIAaABlAGwAbABvACAAdwBvAHIAbABkACIA"}'
```

`{"post_id": "my-run-43", "get_installation": true}` posts back the
installation's paths and, under `tags`, the step 2 body:

```json
{
  "service_executable_path": "/usr/local/bin/rewst_remote_agent/YOUR_ORG_ID/agent_smith.linux.bin",
  "agent_executable_path": "/usr/local/bin/rewst_remote_agent/YOUR_ORG_ID/agent_smith.linux.bin",
  "config_file_path": "/etc/rewst_remote_agent/YOUR_ORG_ID/config.json",
  "service_manager_path": "/usr/local/bin/rewst_remote_agent/YOUR_ORG_ID/agent_smith.linux.bin",
  "tags": {"agent_version": "v1.8.0", "hostname": "web-01", "org_id": "YOUR_ORG_ID"}
}
```

#### Cancelling a command

`{"post_id": "my-cancel-7", "cancel": "my-run-42"}` stops the command
whose `post_id` is `my-run-42` (sc-132990). The agent acts on it the
moment it arrives, never behind the commands in its worker queue, so it
works when every worker is busy:

| The command named is | What happens | It posts back |
|---|---|---|
| running | its whole process tree is killed, the same kill the per-command timeout uses (a process group on Linux and macOS, the job object on Windows) | `{"error": "command cancelled", "output": "<what it wrote so far>", "cancelled": true}`, with stderr after `command cancelled: ` and the truncation fields when they apply. One that exits on its own as the cancel lands posts its own result instead |
| received and waiting for a worker, or held for a pending update | it never runs; a redelivery is acknowledged and not run | `{"error": "command cancelled before it started", "output": "", "cancelled": true}` at once |
| anything else: finished, posting its result, never received, already cancelled, or left started by an agent that stopped (the restart reports that one as `interrupted`) | nothing | nothing more |

The request's own `post_id` gets what it found:

```json
{"error": "", "output": "cancelled the running command my-run-42; it posts back its own result", "cancel_target": "my-run-42", "cancel_outcome": "running"}
```

`cancel_outcome` is `running`, `queued` or `not_found`. Only `not_found`
carries an `error` (`not found: no running or queued command has post_id
my-run-42`): the workflow's signal that the cancel came too late, or
before the command arrived. Without a `post_id` the request is acted on
and nothing is posted for it. Give it a `post_id` of its own, not the
command's: the journal keys both by `post_id`, so a cancel reusing the
command's is acknowledged as a redelivery and ignored.

The request is not queued or replayed, but it is recorded once acted on,
so a redelivery is acknowledged without acting on it twice. A command
cancelled while it waited stays in the journal, marked cancelled, until
its result is posted, so an agent that stops first posts it on the next
start rather than running it. A command the agent had to accept without
the journal (the journal was failing, see "Message Delivery Guarantee")
can be cancelled once it runs, not while it waits. Cancelled commands are
counted in the twin's `health.commands.cancelled_total` and
`--diagnostic`'s Fleet Health, not as completed. Proven end to end by
`hermetic-fleet-health`: a five-minute command is cancelled mid-run, its
result arrives `cancelled` with the kept output, the twin's in-flight
list clears, and a second cancel for it answers `not_found`.

### 6. The result postback

With your own MQTT broker, `mqtt_results_topic` publishes this same body to
the broker instead, in an envelope that carries the post id, with no HTTPS
request at all; see "Results over the broker" (sc-143991). Otherwise:

| | |
|---|---|
| URL | By default `https://{rewst_engine_host}/webhooks/custom/action/{post_id}`, with every `:` in `post_id` replaced by `/` (`my:run:42` → `.../action/my/run/42`) and nothing escaped. With `postback_url` set (sc-139472), that template instead: `{post_id}` replaced by the post id **path-escaped** (`my/run 42` → `my%2Frun%2042`; `:` is kept). Either way it is HTTPS, with a certificate the host's system trust store accepts, or one issued by a CA in `postback_ca_pem` (below). There is no option to skip verification |
| Method | `POST` |
| `Content-Type` | `application/json` |
| `x-rewst-agent-smith-version` | `MAJOR.MINOR.PATCH` |

```json
{"error": "", "output": "hello world\n"}
```

| Field | Present | Meaning |
|---|---|---|
| `output` | when the command ran | stdout |
| `error` | always | stderr when the command ran; otherwise the reason it did not run (`{"error": "illegal base64 data at input byte 4"}`, a failed `get_installation`, `{"error": "noop"}` for a message with neither key). The exit status is logged, never reported, so a script that exits non-zero without writing to stderr looks like success |
| `timed_out` | when `true` | killed at `command_timeout_seconds` |
| `truncated`, `output_bytes_produced`, `output_bytes_kept` | when truncated | output past `max_output_bytes` was discarded |
| `interrupted` | when `true` | the agent stopped mid-command and reports it rather than re-running it |
| `cancelled` | when `true` | a cancel request stopped it, running or before it started (see "Cancelling a command") |
| `cancel_target`, `cancel_outcome` | on a cancel request's own result | the `post_id` it named and what it found |

**Your own results URL.** `postback_url` is an `https://` URL with a host and
exactly one `{post_id}`, in its path - for example
`https://results.example.com/agent-smith/{post_id}`. Set it with
`--postback-url` at install (it wins over a `postback_url` your config
endpoint sends, which is kept otherwise), or with `--update --postback-url`
later; `--update` changes it only when the flag is given, and
`--postback-url ""` restores the default. Once it is set, `rewst_engine_host`
is no longer required. It is not a device-twin setting. Install and
`--update` refuse an invalid template; a `config.json` edited by hand into
one is ignored at service start with one Error, and results go to
`rewst_engine_host`. The URL is built in one place (`Device.ResultURL`) for
the in-line postback, the spool (an entry spooled before a change is
retried at the template in effect: entries keep the post id, not the URL)
and `--diagnostic`'s engine check, which sends its `HEAD` to the template's
URL for the post id `diagnostic`. A `user:password@` in it is masked in the
log, the install's configuration line and the support bundle.

**A results server behind a private CA.** `postback_ca_pem` (sc-143993) holds
PEM certificates the agent trusts **on top of** the host's system trust
store, so an internal results server works without installing its CA on every
host. Your config endpoint can send it, or give the CA's certificate in a
file, which wins over the endpoint's value at install:

```bash
./rewst_agent_config --org-id YOUR_ORG_ID --update --postback-url 'https://results.internal.example/agent-smith/{post_id}' --postback-ca-file ./internal-ca.pem
```

- It is for the postback alone, wherever that goes: the `postback_url`
  template or `rewst_engine_host`, in-line and from the spool, and
  `--diagnostic`'s engine check, which says so (`Trust: the system trust
  store and postback_ca_pem`). The config fetch, the auto-updater and an
  `https://` proxy are still checked against the system store, and a broker
  against that and `mqtt_ca_pem`. With `mqtt_results_topic` nothing is
  posted, so it is not used.
- The file is read once, when you run the command, and its certificates are
  saved in `config.json`; the service never needs the file. `--update`
  changes the value only when the flag is given. An **empty file** clears
  it; an empty path (`--postback-ca-file ""`) is refused, so an unset
  variable in a script cannot drop the CA.
- Only the certificates are saved. A byte-order mark, Windows line ends and
  text around the PEM blocks are accepted and dropped. So is a block that is
  not a certificate the agent can read, with one Warn that counts them
  (`Some of postback_ca_pem is not a certificate the agent can read and is
  left out`), as long as one certificate is left.
- Install and `--update` refuse a value with no readable certificate
  (`postback_ca_pem holds no PEM certificate`), a file over 1 MiB, and
  anything with a private key in it (`postback_ca_pem holds a private key:
  give only the CA's certificate`). Certificates are not secrets, so the
  field is shown as it is in the install's configuration line and the support
  bundle, and a key must never be in it.
- A `config.json` edited by hand into an invalid value is ignored at service
  start with one Error (`Ignoring the configured postback_ca_pem; verifying
  the postback against the system trust store alone`), and `--diagnostic`
  reports it as `engine.postback_ca`. A valid one is named at start: `The
  postback trusts postback_ca_pem on top of the system trust store`.
- Its certificates' expiry is watched like a broker's: a Warn 30 days ahead
  and an Error once the field holds no valid certificate, in the health
  object's `certificates` list and as `engine.postback_ca_expiry` in
  `--diagnostic` (sc-143994; see "Certificate expiry" under "Or: your own MQTT
  broker").
- It is not a device-twin setting. Changing it restarts the service, like
  every `--update`. `--verify-update` waits for the agent to subscribe, not
  for a postback, so a wrong CA passes it: run `--diagnostic` afterwards. A
  result the TLS check refuses (`Failed to send postback ... tls: failed to
  verify certificate`) is treated like an engine that does not answer: it is
  retried, spooled, and delivered once the CA is right.
- An agent from before this field ignores it and trusts the system store
  alone, and an `--update` run with such a version drops it from
  `config.json`. A rolled-back update restores `config.json` as it was.

**Proven end to end by** `hermetic-postback-ca`: the fixture serves a second
postback receiver with a certificate from a CA no step installs on the
runner. Without the field the result is refused, spooled, and `--diagnostic
--json` fails `engine.reachable`; after an `--update --postback-ca-file` the
spooled result and the next one arrive, and the diagnostic passes.

How your engine's answer is read (`attemptPostback`):

| Engine answers | The agent |
|---|---|
| exactly `200` | delivered. **No other 2xx counts**: a `201`, `202` or `204` falls into the rows below |
| `400` whose body parses as a JSON object whose `error` string contains `fulfilled` (any case) | delivered: a duplicate of a result you already have |
| `429` (any body), or `503` with a `Retry-After` header | **throttled** (sc-132997): retried after the time the header names, floored at the backoff the attempt would have waited anyway and capped at 64 s (the backoff ceiling), or after the backoff itself without a header; then spooled, with the wait carried into the spool. A throttle is read as the engine being busy, never as a rejection of the result: it is not counted against a spooled entry's attempts, and a `429` with a JSON body used to fall into the row above and drop the result on the spot |
| any other status whose body parses as a JSON object (an `error` key is optional; if present it must be a string) | **final on the spot**: no in-line retry, nothing spooled, a spooled entry being re-tried is removed. This is how an engine says "stop sending this" |
| `5xx`, any status with a body that is not a JSON object, or no answer | retried on the postback backoff (`postback_max_attempts`), then spooled to disk and re-attempted on later connections; an entry the engine keeps answering this way is abandoned after a bounded number of attempts |

So a `204 No Content` ack is counted as the last row and the result is
eventually abandoned; answer `200`. See "Command Result Delivery" for the
spool's bounds. `disable_agent_postback` turns the postback off on Windows
only; on Linux and macOS the executor always posts back.

### 7. A minimal config endpoint

The endpoint is optional: with `--config-json` (step 1) the install reads
step 3's document from a file or stdin instead. When you do want one -
say, to hand every new host its own device - twenty-odd lines of
standard-library Python answer step 2 with step 3.
It checks the secret before reading anything and answers a bad request
without crashing:

```python
import json
from http.server import BaseHTTPRequestHandler, HTTPServer

CONFIG = {"configuration": {
    "device_id": "web-01-device", "rewst_org_id": "YOUR_ORG_ID",
    "rewst_engine_host": "engine.your.server",
    "shared_access_key": "<device key>", "azure_iot_hub_host": "your-hub.azure-devices.net",
}}

class Configure(BaseHTTPRequestHandler):
    def do_POST(self):
        if self.headers.get("x-rewst-secret") != "YOUR_SECRET":
            self.send_response(401); self.end_headers(); return
        try:
            host = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))))
            print("configuring", host.get("hostname"), host.get("org_id"))
        except (ValueError, TypeError):
            self.send_response(400); self.end_headers(); return
        body = json.dumps(CONFIG).encode()
        self.send_response(200); self.send_header("Content-Type", "application/json")
        self.end_headers(); self.wfile.write(body)

HTTPServer(("0.0.0.0", 8080), Configure).serve_forever()
```

For your own broker (see "Or: your own MQTT broker"), serve this
configuration instead; the handler is the same:

```python
CONFIG = {"configuration": {
    "device_id": "web-01-device", "rewst_org_id": "YOUR_ORG_ID",
    "rewst_engine_host": "engine.your.server",
    "broker": "mqtt", "mqtt_broker_url": "tls://mqtt.your.server:8883",
    "mqtt_username": "web-01-device", "mqtt_password": "<the device's broker password>",
}}
```

The sample speaks plain HTTP for a lab; the secret travels in the clear,
so put TLS in front of it (and use `https://` in `--config-url`) for
anything beyond that. It also hands every host the same device, so it
serves one host: for a fleet, create a device per host through IoT Hub's
registry (the service SDKs or the REST API) and answer with that device's id
and key. Nothing in the request is unique on its own (`hostname` and
`mac_address` repeat on machines cloned from one image), so key on more than
one field, or create a new device for every install and retire the stale
ones; with your own broker, create a login per host on it instead. Then
send step 5's message to the device through your hub, or publish it to the
device's command topic on your broker, and receive step 6's postback at
`https://engine.your.server/webhooks/custom/action/...`.

For the whole loop with nothing but the repository, the hermetic e2e jobs
in `.github/workflows/e2e.yml` run real installs against two fixtures that
are starting points rather than drop-in servers: `test/stubconfig` (built
with the `integration` tag; serves a fixed configuration, checks no secret,
and answers an oversized body unless its mode file says otherwise) and
`test/stubbroker` (a hub and engine in one process; needs `-host` and
`-ca-out`, and its CA installed in the host's trust store).

## Update

Once installed, the agent can be updated and configured using the config executable. The optional parameters are also available.

```bash
./rewst_agent_config --org-id YOUR_ORG_ID --update --logging-level info --syslog --disable-agent-postback --no-auto-updates --mqtt-qos 1
```

An `--update` run by hand returns as soon as the service starts and exits `0`
whether or not the updated agent works. Add `--verify-update` to have it wait
for the agent to subscribe, roll back when it does not, and report the outcome
in its exit status - for a script or an RMM pushing a release to many
endpoints. See "Verifying a manual update" under "Rolling back a failed
update".

```bash
./rewst_agent_config --org-id YOUR_ORG_ID --update --verify-update
```

## Service Mode

Once configured, the agent can run in service mode using the generated configuration:
```bash
./rewst_agent_config --org-id YOUR_ORG_ID --config-file /path/to/config.json --log-file /path/to/agent.log
```

## Diagnostic Mode

The diagnostic mode provides an interactive menu to validate an installed agent without needing to inspect log files or know platform-specific service commands. It is useful for troubleshooting connectivity issues, verifying permissions, and confirming the agent is healthy.

### Usage

Run without an org ID to scan all installed agents:

**Windows:**
```cmd
rewst_agent_config.win.exe --diagnostic
```

**Linux:**
```bash
sudo ./rewst_agent_config.linux.bin --diagnostic
```

**macOS:**
```bash
sudo ./rewst_agent_config.mac-os.bin --diagnostic
```

To target a specific organization directly:

```bash
./rewst_agent_config --org-id YOUR_ORG_ID --diagnostic
```

### Interactive menu

Once launched, the menu guides you through the following checks:

```
[1] Scan installed agents and check status
[2] Test command execution
[3] Test hub and engine connectivity
[4] Test temp directory write access
[5] View live log data
[6] Run all checks
[0] Exit
```

| Option | What it checks |
|--------|---------------|
| **1** | Lists all installed agents with running/stopped status and config details (device ID, IoT Hub, engine host, log level) |
| **2** | Runs a test command using the platform shell (PowerShell on Windows, Bash on Linux/macOS) and confirms execution succeeds |
| **3** | Attempts TLS connections to the agent's IoT Hub on port 8883 (MQTT) and port 443 (WebSocket), directly and through the proxy in effect, and names the transport the agent would use; then checks the Rewst engine host every command result is posted back to with a TLS handshake and an HTTPS `HEAD`, and shows how many results are waiting in the postback spool (sc-132998). Prints troubleshooting tips for whichever is unreachable |
| **4** | Creates a test file in the scripts temp directory and reads it back to confirm write access |
| **5** | Opens the agent log file and tails it in real time. Press Ctrl+C to stop |
| **6** | Runs checks 1–4 in sequence |

Every check reads the agent the menu listed from the directory it was found
in (sc-133000): the scan walks the data root - `/etc/rewst_remote_agent`,
`/Library/Application Support/rewst_remote_agent`,
`%PROGRAMDATA%\RewstRemoteAgent` - and each agent's data directory, config
and log are the ones under it, which the directory check, the live log
viewer, Fleet Health and the bundle then use. Before this the menu scanned
one root and the checks resolved the data directory again through the
installer's path helpers, which on Windows build it from `PROGRAMDATA` with
no fallback: in a service or scheduled-task environment without the
variable the scan listed the agent under `C:\ProgramData` while Fleet Health
looked for `health.json` under a relative `RewstRemoteAgent\<org>` beside
the working directory and reported "No fleet-health report yet" for an
agent that had one. The path helpers now fall back to `C:\ProgramData` the
way the scan always did, so the service, the installer and the diagnostic
name one directory whether or not the variable is set; installing still
refuses a missing `PROGRAMDATA`. An `--org-id` the scan did not find is
resolved under the same root, so the directory check names the directory
that is missing rather than probing a different one.

### Collecting a support bundle

When opening a support case, ask for a bundle rather than for the config
file, the log and a description of the journal and spool directories:

```bash
sudo ./rewst_agent_config.linux.bin --org-id YOUR_ORG_ID --diagnostic --bundle
```

`--diagnostic --bundle` (sc-129690) runs the checks without the menu and
writes one zip, by default `diagnostic-<org>-<timestamp>.zip` in the working
directory (not the agent's data directory, which is owner-only and never
swept), and prints its path and size. `--bundle-path` chooses where it goes
(sc-132995): a file, a directory (the default name inside it), or `-`, which
streams the zip to stdout with every console section and the closing line on
stderr, so an RMM one-liner can ship it without touching the disk:

```bash
sudo ./rewst_agent_config.linux.bin --diagnostic --bundle --bundle-path - | curl -T - https://files.example.com/case-1234.zip
```

`--org-id` may be left out when only one agent is installed. It holds:

| Entry | Contents |
|---|---|
| `config.json` | The configuration with `shared_access_key` and `github_token` (`agent.SecretConfigKeys`, the one list of credential fields) replaced by `***` and the proxy URL's credentials masked. The certificate fields - `postback_ca_pem`, `mqtt_ca_pem` and `mqtt_client_cert_pem` - are shown, unless one holds a private key (install refuses that, so only an older install or an edit by hand leaves one): that field is `***`, and its key is scrubbed from every other entry (sc-151164) |
| `logs/` | The last 2 MiB of the log and of every rotated copy, each starting at a line boundary (a cut inside a line drops that partial line; a tail with no line boundary at all is kept whole); a copy `log_compress` gzipped is carried decompressed under its plain name (sc-132996) |
| `journal.txt` | The command journal's files - name, size, modification time, and for each entry its key, `received_at`, `started_at` (or a tombstone's `completed_at`) - never a command |
| `spool.txt` | The postback spool's files - name, size, modification time, and for each entry its post id, `created_at`, age, attempts, `last_attempt_at`, `next_attempt_at` (the time the engine's last throttle allowed the next attempt, sc-132997) and `last_error` (why the engine kept rejecting it) - never a result |
| `service.txt` | The service manager's own account of the service, rendered by the service package's `Describe` (sc-132999): `systemctl status` and `show` on Linux, `launchctl print` on macOS, and on Windows the SCM's status and registration read through the same handle the agent manages the service with (what `sc queryex` and `sc qc` show, never the configured password); bounded by 30 seconds |
| `host.txt` | The host information section |
| `diagnostic.txt` | The console output of the other checks: whether `config.json` loads as the agent's configuration (first; one that is JSON but does not load is reported with the parse error), service status, command execution, connectivity, temp directory and fleet health - the same checks, in the same order, as `--diagnostic --json` |
| `health.json` | The fleet-health report the service last published, when there is one, with each running command's `last_output_line` replaced by `(withheld from the bundle)` - the Fleet Health section withholds it the same way, so the bundle never carries command output |
| `version.txt` | The agent version the service reports, and the bundling tool's version and platform |

The bundle must be written elevated, and it is handed to whoever asked for
it (sc-132995) once the atomic rename has completed, so a failure can never
leave a partial file with the wrong owner: under `sudo` on Linux and macOS the
file is `chown`ed to `SUDO_UID`/`SUDO_GID`, the user who typed the command,
who could otherwise not attach a root-owned `0600` file to the support case
without a second `chown`; on Windows the console session's user is granted
read access on the file through `icacls` (`utils.GrantReadAccess`), since an
elevated prompt writes a file a standard-user session may not be able to
open, and with no one at the console (a headless RMM run) the process's own
account is named instead. The closing `Diagnostic bundle written:` line
states the owner or the grant, or why the hand-over was not done; a hand-over
that fails is reported on that line rather than failing the bundle, which is
there for whoever can read it.

Redaction is not only the config file: the secret values found in the config
file - the shared access key, the GitHub token and the proxy credential (a
password, or a user name with no password in its `name@` URL form, so a user
name that is also the host name is not scrubbed out of every entry) - are
replaced by `***` in **every** entry, raw and in their JSON-escaped form.
Install itself no longer writes the credentials into the log: the
`Received configuration` line carries them as `***` (`Device.Redacted`), so a
reinstall that rotated the key does not leave the superseded key in a rotated
log where no redaction of the *current* config could find it; the scrub still
covers logs written by an agent installed before that change. The archive
is read and scrubbed once and the console is written best effort (a closed
pipe loses the echo, never the entry). The zip is written atomically and
never exceeds 25 MiB: the log tails are trimmed until it fits. The log is
opened the way the live log viewer opens it (with `FILE_SHARE_DELETE` on
Windows), so the service's rotation is never blocked by the bundle. Run it
elevated: the data directory is owner-only, and a directory the command
cannot read, a missing agent or several agents without `--org-id` each fail
with a message saying so and a non-zero exit, without writing a file. Every
question the diagnostic asks the service manager - the installed-agent scan,
the Windows SCM fallback scan, the Service Status check and `service.txt` -
goes through the service package's `Status` and `Describe` (sc-132999, see
"Bounded Service and Host-Info Shell-Outs") under a 30-second deadline, so a
wedged SCM or a D-Bus stall fails one query instead of hanging the bundle
before it writes anything, and the diagnostic cannot disagree with the
install, update and uninstall paths about whether the service is running.

**Proven end to end by** `hermetic-proxy`, whose agent holds both a shared
access key and a proxy password: the job writes a bundle, checks every entry
is present and `config.json` is redacted, asserts neither secret appears
anywhere in it, asserts the file was handed over (the helper runs under
`sudo` on Linux and macOS, so the file must be owned by `SUDO_UID`; on
Windows the runner's user must hold a read grant), streams a second bundle
through `--bundle-path -` and checks the zip on stdout carries the same
entries while stderr carries the sections and the closing line, writes a
third into a directory and checks the default name inside it, then sets
`worker_count` to a string in the installed `config.json` for one more bundle
and checks `diagnostic.txt` opens with a Configuration section naming it
(sc-133003; the file is restored byte for byte), and asks for a
bundle of an org that is not installed, which must fail clearly and leave no
file. Every bundle it checks (and the one `hermetic-fleet-health` writes
under a running command) must also carry the service manager's account of
the service: `service.txt` names it without an error and the Service Status
section reports it `RUNNING` (sc-132999), on all three platforms.

### Scripting the diagnostic

An RMM script or a Rewst workflow that wants to know whether the agent on an
endpoint is healthy should not scrape `[PASS]`/`[FAIL]` lines.
`--diagnostic --json` (sc-132994) runs the bundle's checks plus the host
information without the menu and prints one JSON document on stdout, and
nothing else there:

```bash
sudo ./rewst_agent_config.linux.bin --org-id YOUR_ORG_ID --diagnostic --json
```

The exit code is the verdict, so a script can branch without parsing:

| Exit | Meaning |
|---|---|
| `0` | Every check passed (`"ok": true`) |
| `2` | At least one check failed (`"ok": false`, the failures named in `"failed"`) |
| `1` | No document was written: a usage error, no agent installed (or several without `--org-id`), or a data directory this process cannot read - run it elevated, like the bundle. The reason is on stderr |

```json
{
  "org_id": "a1b2c3d4-...",
  "agent_version": "v1.11.0",
  "diagnostic_version": "v1.11.0",
  "platform": "linux/amd64",
  "generated_at": "2026-11-27T12:00:00Z",
  "ok": true,
  "failed": [],
  "checks": [
    {"name": "config.load", "section": "Configuration", "ok": true, "advisory": false, "detail": "config.json loads as the agent's configuration"},
    {"name": "service.status", "section": "Service Status", "ok": true, "advisory": false, "detail": "a1b2c3d4-... - RUNNING: active (running) (rewst_remote_agent_a1b2c3d4-...)", "raw": "active (running)", "service": "rewst_remote_agent_a1b2c3d4-...", "state": "running"},
    {"name": "hub.direct_8883", "section": "MQTT/WebSocket Connectivity", "ok": false, "advisory": true, "detail": "MQTT TLS connection to hub.example:8883 (direct)", "host": "hub.example"},
    {"name": "hub.proxy_443", "section": "MQTT/WebSocket Connectivity", "ok": true, "advisory": true, "detail": "WebSocket connection to hub.example:443 through the proxy", "host": "hub.example", "proxy": "http://agent:xxxxx@proxy:3128", "proxy_source": "proxy_url"},
    {"name": "hub.transport", "section": "MQTT/WebSocket Connectivity", "ok": true, "advisory": false, "detail": "The agent connects with MQTT over WebSocket (443) through http://agent:xxxxx@proxy:3128", "transport": "MQTT over WebSocket (443) through http://agent:xxxxx@proxy:3128"}
  ],
  "health": {"agent_version": "v1.11.0", "health": {"...": "..."}, "commands": {"in_flight": []}},
  "host": {"hostname": "...", "operating_system": "...", "org_id": "a1b2c3d4-...", "...": "..."}
}
```

(`checks` is abridged above.) Every check has `name`, `section`, `ok`,
`advisory` and `detail`, then its own fields. `detail` is the text the
console prints after `[PASS]` or `[FAIL]`: each check is recorded where it
prints, so the menu, the bundle's `diagnostic.txt` and the document are
three renderings of one result rather than parallel code paths. The names
are stable:

| Check | Passes when | Fields |
|---|---|---|
| `config.load` | `config.json` loads as the agent's configuration; a file that does not is reported here, not refused | |
| `service.status` | The service manager reports the service running | `service`, `state` (`running`, `stopped`, `pending`, `paused`, `unknown`), `raw` (the manager's own words) |
| `command.execution` | The platform shell runs a test command | `shell`, `elapsed_ms`, `output` |
| `hub.configured` | Only reported when it fails: no configuration or no hub host, and no hub checks follow | |
| `hub.proxy_url` | Only reported when it fails: the saved `proxy_url` is invalid and ignored | |
| `hub.direct_8883`, `hub.direct_443` | A TLS handshake to the hub on that port, directly (**advisory**) | `host` |
| `hub.proxy_443` | The same on 443 through the proxy in effect, when one applies (**advisory**) | `host`, `proxy` (credentials masked), `proxy_source` |
| `hub.transport` | One of those paths is the one the agent would use, in its own order | `transport` |
| `hub.broker` | A generic MQTT broker only (sc-139471), instead of the three above: the connection `mqtt_broker_url` names, TLS checked against the system store and `mqtt_ca_pem` with the client certificate (**advisory**; `hub.transport` is the verdict) | `broker` (credentials masked), `transport`, `error` |
| `hub.broker_certificates` | A generic MQTT broker with `mqtt_client_cert_pem` or `mqtt_ca_pem` only, once its settings are valid (an invalid one is `hub.configured`'s failure) (sc-143994; reported before the probe, whether or not it connects): no certificate the connection is made with has expired with nothing to take its place (see "Certificate expiry"). It passes with each certificate's expiry in `detail`; with one 30 days or fewer from expiry, not yet valid, or an expired CA beside a valid one, it still passes, `detail` starts `Warning:` and `warning` is `true`; it fails once one has expired with nothing to take its place, and `detail` starts `Expired:`. **Not advisory** | `certificates` (each with `subject`, `role`, `field`, `not_after`, `expired`, `status` - `valid`, `expiring`, `not_yet_valid`, `superseded` or `expired` - and `days_left`, whole days rounded toward zero, so `0` on the last day and on the first day after expiry and negative after that), `warning` |
| `engine.configured`, `engine.proxy_url` | As for the hub, for `rewst_engine_host` | |
| `engine.postback_ca` | Only reported when it fails: the saved `postback_ca_pem` is invalid and ignored (sc-143993) | |
| `engine.postback_ca_expiry` | `hub.broker_certificates` for the certificates in a valid `postback_ca_pem` (sc-143994), on either broker, while results are posted over HTTPS; not reported without the field, for an invalid one (`engine.postback_ca` is), or with `mqtt_results_topic`. **Not advisory** | as `hub.broker_certificates` |
| `engine.direct`, `engine.proxy` | A TLS handshake to the engine host, directly and through the proxy, checked against the system trust store and `postback_ca_pem` as the postback is (**advisory**) | `host`, and for the proxy `proxy`, `proxy_source` |
| `engine.reachable` | A `HEAD` along the path the postback client would take, with the same trust, gets any answer: the postback URL for the post id `diagnostic`, Rewst's path or the `postback_url` template's | `url` (credentials masked), `via`, `status` |
| `engine.results_topic` | Only with `mqtt_results_topic` (sc-143991), **advisory**: passes naming the topic results are published to, and then stands in for `engine.configured` through `engine.reachable`, which are not run (the broker check covers the path; nothing is published). Fails only to say a saved topic is invalid and ignored, and the HTTPS checks then run as usual | `topic` |
| `engine.spool` | No result is waiting in the postback spool | `waiting`, `oldest_created_at` |
| `scripts_dir.secure`, `scripts_dir.write`, `scripts_dir.read_back` | The scripts directory is hardened, writable and reads back | |
| `data_dir.exists` | The agent's data directory exists | |
| `fleet_health.report` | The service has written its fleet-health report | |
| `host.info` | The host information the agent reports at install could be gathered | |

An **advisory** result is evidence for another check's verdict, not a
verdict itself: `hub.transport` and `engine.reachable` decide whether the
agent gets through, so a direct port that a proxy-only network blocks shows
`"ok": false` without failing the document or the exit code. A section that
cannot run reports only the check that says why (no configuration: the
`*.configured` checks, and no path checks).

`health` is the fleet-health report the service last wrote (`null` before
its first one) with each running command's `last_output_line` replaced by
`(withheld from the report)`, and `host` is the host information (`null`
when it could not be gathered); `agent_version` is the version the running
service reported, `diagnostic_version` the binary that ran the checks. The
document is scrubbed like the bundle: the proxy is shown through the same
masking as the console, and the secret values in `config.json` (the shared
access key, the GitHub token, the proxy credential) are replaced by `***`
anywhere they would appear. The console rendering is not printed beside it,
so stdout parses whole: `jq -e .ok` or `ConvertFrom-Json` read it directly.

**Proven end to end by** `hermetic-proxy`, whose agent reaches everything
only through an authenticated proxy: it runs `--diagnostic --json` and
asserts the exit is `0`, the document's `ok` agrees, `hub.proxy_443`,
`hub.transport`, `engine.proxy` and `engine.reachable` pass, `hub.direct_8883`
fails (as an advisory result), and the proxy password appears on neither
stdout nor stderr (`hermetic-assert-diagnostic-json`, driven by
`test/hermeticscripts` against a fake). `hermetic-generic-broker` runs it
too: `hub.broker`, `hub.transport` and `hub.broker_certificates` pass, and
the last one's `detail` names the stub broker's CA expiry, which the script
reads from the CA file (sc-143994).

### Example output

```
  ╔══════════════════════════════════════════════════╗
  ║         Agent Smith Diagnostic Mode              ║
  ║         Version: v1.1.0                          ║
  ║         Platform: windows/amd64                  ║
  ╚══════════════════════════════════════════════════╝

  ── Installed Agents ──

    [PASS] a1b2c3d4-... - RUNNING (RewstRemoteAgent_a1b2c3d4-...)
      Device ID:    device-xyz
      IoT Hub:      abc123.azure-devices.net
      Engine Host:  engine.rewst.io
      Log Level:    info
      Syslog:       false
      Auto-Updates: true
      MQTT QoS:     1

  ── MQTT/WebSocket Connectivity ──

    Host: abc123.azure-devices.net
    Testing MQTT (TLS port 8883)... OK
    [PASS] MQTT TLS connection to abc123.azure-devices.net:8883
    Testing WebSocket (port 443)... OK
    [PASS] WebSocket connection to abc123.azure-devices.net:443

  ── Engine Connectivity ──

    Host: engine.rewst.io
    Proxy: none
    Testing HTTPS (port 443, direct)... OK
    [PASS] TLS connection to engine.rewst.io:443 (direct)
    Testing HEAD https://engine.rewst.io/webhooks/custom/action/diagnostic (direct)... HTTP 404
    [PASS] Engine answers HTTP 404 at https://engine.rewst.io/webhooks/custom/action/diagnostic (direct)
    [PASS] Postback spool: empty
```

## Uninstallation

To remove Agent Smith from your system:

```bash
# Replace with your organization ID
./rewst_agent_config --org-id YOUR_ORG_ID --uninstall
```

This will stop the service, remove configuration files, and clean up system
service registrations. If a directory cannot be removed — a file held open by an
AV scanner, for example — the remaining directories are still removed and the
paths that survived are named in the log (see "Completing Uninstall When a
Directory Cannot Be Removed" below).

## Features

- **Cross-platform**: Runs on Windows, Linux, and macOS
- **Secure**: MQTT over TLS to Azure IoT Hub or to your own MQTT broker, and HTTPS for results (or, with your own broker, its TLS connection)
- **Extensible**: Plugin system for custom notifications and integrations
- **Reliable**: Automatic reconnection and error handling
- **Lightweight**: Minimal resource footprint

## How It Works

1. Agent connects over MQTT to Azure IoT Hub, or to an MQTT broker you run (see "Or: your own MQTT broker")
2. Receives command execution requests from Rewst workflows
3. Executes commands using PowerShell (Windows) or Bash (Unix/Linux/macOS)
4. Returns results back to the Rewst platform over HTTPS, or publishes them to your own broker (`mqtt_results_topic`)
5. Reports its version, health and running commands in the IoT Hub device twin, or on your own broker's `mqtt_reported_topic` with its presence on `mqtt_status_topic`
6. Takes runtime settings - logging level, timeouts, worker count, updates, proxy - from the device twin's desired properties, or from your own broker's `mqtt_desired_topic`, without a reinstall
7. Supports system information collection and custom plugins

### Message Delivery Guarantee

Incoming commands are handed to a buffered queue drained by a pool of
command-execution workers. Two mechanisms together make sure a command the
broker has handed over is never silently lost.

**Back-pressure.** When the queue fills (a burst of commands, or execution slow
enough to keep every worker busy), the subscribe callback **blocks instead of
dropping**: it waits until a worker frees a slot. The agent acknowledges a
message only after the callback returns, so a saturated agent stops
acknowledging and the broker holds later commands rather than the agent
discarding them. The queue is a `cycleQueue` (`cmd/agent_smith/cycle_queue.go`):
every send holds a read lock for its duration and the cycle's teardown takes the
write lock before closing the channel, after raising the draining signal without
the lock so a blocked sender lets go first. A command arriving at exactly the
instant a connection cycle ends is therefore turned away (and, being journaled,
replayed on the next cycle) rather than sent into a closed channel - until
sc-119839 that race produced a `send on closed channel` panic that was survived
only because the receive path recovers panics, and it abandoned a journal replay
pass mid-loop. The stress test that drives producers against teardown 1 000
times runs under the race detector in the normal suite.

**A durable command journal.** Before a command is acknowledged to the broker
it is written to `<data directory>/command_journal`, one file per command. The
acknowledgement therefore means *"durably accepted"*, not *"buffered in
memory"*. If the agent process dies — a crash, an OOM kill, a force-stop, host
power loss — with commands queued or executing, their journal entries survive
and the next start replays them. *Durably* includes power loss: every journal
record is written through `utils.WriteFileAtomic`, which writes a temporary file,
fsyncs it, renames it into place and then fsyncs the directory (the file sync is
the bound on Windows, which has no directory fsync), so the PUBACK is sent only
once the entry is on the storage device rather than in the page cache. Until
sc-119835 the write was temp-then-rename without any fsync, which is atomic
against a crash of the agent process but not against a power loss or kernel
panic: the rename could reach the disk with the file's contents still in memory,
leaving a zero-length entry that the next start logged as unreadable and removed
— the command neither ran nor was reported. The same helper backs the postback
spool, the config file and the agent binary. The one remaining gap is a
filesystem or device that acknowledges fsync before the data is actually durable,
which is outside the agent's control. The per-write cost is recorded on every
Test workflow run (`Record the per-write fsync cost`). After a restart:

- a command that had **not started** executes exactly as it would have;
- a command that **had started** is **reported back to the engine as
  interrupted** (`"interrupted": true` in the result) rather than run again — a
  partial first run of a non-idempotent script followed by a second full run is
  the failure mode at-least-once delivery is most often criticised for, so the
  receiving workflow gets the facts and decides whether to re-issue;
- a command the previous process **saw** age past one hour (the broker's own
  default message TTL) before it died is reported as expired and discarded.
  Age is measured on **clock evidence**, not on the wall clock at replay
  (sc-119838): the agent keeps a heartbeat file (`heartbeat`, in the journal
  and spool directories) holding the latest wall clock it has observed,
  rewritten at most once a minute, and a record a previous process left behind
  has aged by that heartbeat minus its timestamp - the time the device spent
  powered off is unobserved and does not count. Replay happens at the start of
  a connection cycle, which on a fresh boot is exactly when the clock is least
  trustworthy: a device without a battery-backed RTC, or a VM restored from a
  snapshot, boots with its clock in the past and steps forward by hours or days
  when NTP syncs, and before this every command queued seconds before the
  reboot looked a day old and was reported expired. The price is that a command
  which aged past the limit entirely while the device was off is replayed
  rather than expired, because the agent cannot prove the time passed; the
  design errs on that side because discarding is the silent, confident outcome
  the journal exists to prevent. If the clock is found **earlier** than the
  evidence - a backward step - an Error is logged once, the cycle that noticed
  it expires and prunes nothing, and the evidence restarts from the new clock,
  so a stale tombstone is never pruned early and a redelivered command never
  runs twice because time appeared to go backwards; the first run after
  installing this version (no heartbeat yet) is treated the same way. The
  postback spool's age bound follows the same rule.

A completed command leaves a tombstone for an hour, so a redelivery of the same
message — the broker resends an unacknowledged QoS 1 message on reconnect, and
the acknowledgement for a message the agent has since finished can be lost in
transit — is acknowledged and not executed a second time. The de-duplication
key is the message's `post_id` (what the engine correlates results by), or a
digest of the payload for a message without one.

#### Why the acknowledgement cannot simply wait for execution

The obvious design — acknowledge only once the command has run and posted back
— does not work against Azure IoT Hub. From Microsoft's documentation: a
cloud-to-device message the device has not acknowledged returns to the queue
*"after a visibility timeout (or lock timeout). The length of this timeout is
one minute and can't be changed"*, and *"If the lock expires, the message
returns to Enqueued but the delivery count does not increment"* — so it is
redelivered, and *"messages continue cycling … indefinitely until they
expire."* A command that runs longer than a minute (the default timeout is
thirty) would be redelivered every minute for as long as it ran. Microsoft's
recommendation for long-running work is exactly what the journal does:
*"Complete the cloud-to-device message after the device persists the task
description in local storage."*

#### Where a command can still be lost

The journal is best effort in the same way the postback spool, the syslog
forwarder and the log rotator are: a disk problem must not stop commands from
running. If the journal write fails (disk full, permissions), the command is
accepted in memory and acknowledged anyway — the behaviour before the journal
existed — and the failure is logged once at Error level with an
`AgentCommandJournalDegraded` plugin notification, then once more when it
recovers. A crash in that degraded window loses the queued commands, as it
always did. The journal is bounded to 1000 pending entries; past that it
behaves as if the write failed.

The one case in which the agent leaves a message **unacknowledged on purpose**
is a command that arrives while a connection cycle is tearing down *and* could
not be journaled: there is nowhere to put it, so it is left for the broker to
redeliver after its lock expires — which is what the corresponding Error log
now says. It is counted (`AgentMessageDropped` notification) so it is visible
in monitoring. A journaled command arriving during teardown is acknowledged
and replayed on the next connection. The set that is replayed is captured before the cycle connects and excludes every entry this process has accepted itself, so a command the cycle accepts - or one the previous cycle's workers are still finishing across a reconnect - is never mistaken for a leftover and reported as interrupted or run a second time. Replay is for what a *previous process* left behind.

#### Tuning queue capacity and concurrency

Two optional fields in the device configuration file let high-volume deployments
tune the queue without code changes:

| Config key | Default | Description |
|------------|---------|-------------|
| `worker_count` | `10` | Number of concurrent command-execution workers draining the queue. |
| `message_queue_size` | `100` | Capacity of the buffered inbound message queue before back-pressure begins. |

Both fall back to their defaults when omitted or set to a non-positive value.
Raising `message_queue_size` absorbs larger bursts before back-pressure begins;
raising `worker_count` widens execution parallelism. Example snippet:

```json
{
  "worker_count": 25,
  "message_queue_size": 500
}
```

#### Bounding per-command execution time

Every received command runs under an execution deadline, on by default, so a
script that hangs (infinite loop, blocked on a prompt/`stdin`, stuck network
call) cannot occupy its worker indefinitely. Without a bound, once as many hung
commands accumulate as there are workers the whole pool is exhausted and no
further commands run until the agent reconnects.

Set `command_timeout_seconds` to override how long any single command may run:

| Config key | Default | Description |
|------------|---------|-------------|
| `command_timeout_seconds` | `1800` (30 minutes) | Maximum seconds a single command may run before it is killed and its worker released. |

Each command runs under a derived context with that deadline; if it is exceeded
the command's process group is killed, the worker is freed, and the result
posted back is flagged with `"timed_out": true` (distinct from a normal
non-zero exit) while the event is logged at `Error` level with the `post_id`.
It falls back to the default when omitted or set to a non-positive value, so
the bound can never be disabled by configuration; raise it for workflows with
legitimately long-running commands. Example snippet:

```json
{
  "command_timeout_seconds": 300
}
```

#### Killing the Full Process Tree on Windows

Killing a command's process on timeout or cancellation must also kill whatever
that command spawned — a `Start-Process` call, an installer, a stuck helper —
or the child is reparented and keeps running on the endpoint after the
worker is released, leaking a process per hang. On Unix this is handled by
placing the shell in its own process group and killing the group
(`internal/interpreter/proc_unix.go`); Windows has no process-group
equivalent, so the same guarantee is provided with a **job object**
(`internal/interpreter/proc_windows.go`): the shell process is assigned to a
job created with `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`, and closing the job's
handle — which cancellation now does instead of a plain `Process.Kill` —
terminates every process still assigned to it, direct or descendant. The job
handle is released once the command finishes either way, so a command that
completes normally leaks no handle.

#### Bounding per-command output size

A command's `stdout` and `stderr` are each captured through a **bounded writer**,
so a script that writes a very large volume of output cannot exhaust memory on
the endpoint and get the agent OOM-killed. Once a stream reaches its ceiling,
further bytes from that stream are discarded instead of accumulated, which keeps
the memory one command's output costs the agent a small constant multiple of the
ceiling no matter how much the script writes.

| Config key | Default | Description |
|------------|---------|-------------|
| `max_output_bytes` | `10485760` (10 MiB) | Maximum bytes of command output kept, applied independently to `stdout` and `stderr`. |

The default is far above any legitimate observed command result, so existing
workflows are unaffected. It falls back to the default when omitted or set to a
non-positive value, so the bound can never be disabled by configuration. The
value can also be set at install time with `--max-output-bytes <N>`, or changed
later with `--update --max-output-bytes <N>`.

Truncation is deliberately non-fatal:

- **The command is not killed for being verbose.** It runs to completion (or to
  its `command_timeout_seconds` deadline) with the excess output dropped, so a
  script whose real work succeeds still reports success.
- **The output produced before the ceiling was reached is still delivered** — a
  truncated result is never turned into an empty or error-only one.
- **The result says so explicitly**, so a workflow can tell a truncated result
  from a complete one instead of silently trusting a partial one:

```json
{
  "output": "...the first max_output_bytes of stdout...",
  "error": "...the first max_output_bytes of stderr...",
  "truncated": true,
  "output_bytes_produced": 2097152000,
  "output_bytes_kept": 20971520
}
```

`output_bytes_produced` and `output_bytes_kept` are totals across both streams.
All three keys are **omitted** when the output was captured in full, so a
complete result is byte-identical to what previous releases posted back. A
command that was both verbose and hung carries `"truncated": true` alongside
`"timed_out": true`.

Each truncation is logged **once per command** at `Warn` level with the
`message_id`, the ceiling in effect, and both byte counts — never once per write.

#### Bounding the agent log file on disk

The agent's own log file (`rewst_agent.log` in the data directory) is written
through a **size-bounded rotating writer**, so a long-running installation can
no longer fill the endpoint's system volume — the volume that also holds the
data directory, the postback spool and the operating system. Every other file
the agent writes there was already bounded (the spool by entries and age,
stale scripts and installers by the startup sweeps, command output by
`max_output_bytes`); the log was the last one that was not, and the only one
whose growth was proportional to how long the agent had been doing its job
correctly.

When a write would carry the active file past `log_max_bytes`, the file is
rotated first: `rewst_agent.log` becomes `rewst_agent.log.1`, the previous `.1`
becomes `.2`, and so on up to `.log_max_files`, which is discarded. Rotation
happens in-process on the write that crosses the threshold, not only at
startup, so an agent that stays up for months rotates without a restart. The
worst-case footprint is **`(log_max_files + 1) × log_max_bytes`** plus one
line's overshoot — 60 MiB at the defaults.

| Config key | Default | Description |
|------------|---------|-------------|
| `log_max_bytes` | `10485760` (10 MiB) | Size at which the active log file is rotated. |
| `log_max_files` | `5` | Rotated copies kept (`rewst_agent.log.1` … `.5`); the oldest is discarded on each rotation. |

Both fall back to their defaults when omitted or set to a non-positive value,
so existing deployments need no config change. They can be set at install time
with `--log-max-bytes <N>` / `--log-max-files <N>`, or changed later with
`--update` or, without a restart, through the device twin's `log_max_bytes` /
`log_max_files` (sc-132991; see "Runtime Settings from the Device Twin").
Lowering `log_max_files` also removes any copies numbered above the
new value on the next rotation. A pre-existing oversized log left by an agent
that never rotated is rotated on the first write that crosses the threshold
after upgrade, rather than left in place.

Rotated copies are created by renaming the active file, so they keep its
permissions and stay in the (owner-only) data directory. Rotation never loses
a line: it happens before the write, under the same lock, and the line then
lands in whichever file is open afterwards. It also **prefers a line
boundary**: a writer that delivers one line in several chunks (a notification
plugin's stderr is copied through in whatever pieces the pipe returns) never
has that line split across two files. A crossing that arrives mid-line is
deferred until the line completes; a writer that never terminates a line is
rotated regardless once the file reaches twice the ceiling, so the bound
still holds.

**Rotation is best effort and cannot take the service down.** The writer owns
the file handle and closes it before renaming, which is what lets the rename
succeed on Windows — where a file cannot be renamed while any handle lacking
`FILE_SHARE_DELETE` is open on it. The agent's own handle is the common one.
The one remaining handle that can still block a rename there is the detached
`--update` helper's inherited stdout, for the seconds it takes to start. In
that case (or on a full disk) the current file is reopened and appending
continues, one `[WARN]` line records the failure, rotation is not retried for a
minute so a lasting block cannot flood the file, and one line records the
eventual recovery. This mirrors the syslog forwarder's "counted, not fatal"
posture, and the two writers share one formatter for those lines so they parse
identically. Syslog forwarding itself is unchanged: the on-disk write is always
performed and its result is what `Write` returns.

A rename that succeeds but whose reopen then fails (out of descriptors, a full
disk refusing a new inode) is a different case and is reported as one: the log
is momentarily closed, every write until it reopens is counted, and when it
does reopen a single `[WARN]` line says how many writes were lost. That is
never reported as a rotation failure and never produces a "recovered" line,
because rotation did not fail.

Diagnostic mode's live log viewer (menu option 5) follows the *active* file
across a rotation on every platform. At EOF it compares the identity of the
file it holds open with the file at the log path; when they differ it first
drains whatever the agent wrote to the old file after the viewer's last read,
then reopens the new one and prints a marker line, so no line is skipped. On
Windows the viewer opens the log with `FILE_SHARE_DELETE` (which Go's `os.Open`
does not request) precisely so that its own handle can never be the thing
blocking the agent's rotation for the length of a support session.

##### Compressing rotated copies

Agent logs compress about 10:1, so an operator who raises `log_max_files` to
keep a week of history need not pay for it in plain text. With
**`log_compress`** on (sc-132996) each rotated copy is gzipped into
`rewst_agent.log.N.gz` just after it is rotated:

| Config key | Default | Description |
|------------|---------|-------------|
| `log_compress` | `false` | Gzip each rotated copy (`rewst_agent.log.1.gz` … `.N.gz`). Off leaves the files on disk exactly as before. |

Set it at install with `--log-compress`, on `--update` with `--log-compress`
or `--log-compress=false` (leaving the flag out keeps the saved value, so an
update never turns it off by omission), or through the device twin's
`log_compress` desired property, which applies it at once. Turning it on also
compresses the plain copies already there; turning it off leaves the
compressed copies to shift and age out like any other while new rotations stay
plain. The footprint becomes the active file plus `log_max_files` compressed
copies - at the defaults about 10 MiB plus 5 × 1 MiB instead of 60 MiB - and
the bound in the table above still holds whatever the compression ratio, since
a copy is never larger than its plain form plus gzip's few bytes.

The compression never holds up logging. It runs on its own goroutine after the
rotation that produced the copy: the copy is gzipped into
`rewst_agent.log.N.gz.tmp`, synced, and only then swapped in under the
writer's lock (a rename and a delete, as quick as the rotation itself), and
only if the plain copy is still the same file, the same size and the same age
as when the gzip started - a copy that a further rotation moved to another slot
meanwhile, or that the detached `--update` helper was still appending to
through its inherited handle, is compressed again on the next pass instead of
being replaced by a stale form. The copy is read with `FILE_SHARE_DELETE` on
Windows, so a rotation that arrives during the gzip is never blocked by it. A
slot is never left holding both forms: if the plain copy cannot be removed the
compressed one is. A failure keeps the plain copy, writes one `[WARN]` line
(and one more when compression works again), and is retried at the next
rotation rather than in a loop; a temp file left by a process that exited
mid-gzip is removed by the next pass. Each slot's copy shifts with it in
whichever form it is in, and copies past `log_max_files` are discarded in
both forms.

Everything that reads the log follows: the support bundle lists
`rewst_agent.log.N.gz` and carries it decompressed as `logs/rewst_agent.log.N`
(the same 2 MiB line-boundary tail of the decompressed text, read as a stream
so memory stays bounded; a corrupt copy is reported in its entry rather than
failing the bundle), and the live viewer, which follows the active file
through the handle it holds, is unaffected by the old copy being compressed
and removed. **Proven end to end by** `hermetic-log-rotation`: an agent
installed with an 8 KiB log, two copies and `--log-compress` rotates under a
burst of 100 commands, every copy beside the log must be valid gzip holding
the agent's lines with none plain, none past slot 2 and no temp file left,
and the bundle must carry them as plain text named without `.gz`.

#### Hardening the Command Scripts Directory

Each received command is written to a temporary script file before it is
executed. On Linux and macOS, that file used to be written to a subdirectory
of the shared, world-writable system temp directory
(`os.TempDir()/rewst_remote_agent/scripts/<orgId>`). Because directory
creation is a no-op against a directory that already exists, any local
unprivileged user could pre-create that directory — or simply wait for a
`tmpfs` `/tmp` to reset on reboot — with permissive ownership and mode before
the agent ever ran, and the agent would silently reuse it exactly as found.
Combined with the write, close, and path-based re-open the executor used to
hand the script to the shell, a local user able to write into that directory
could in principle swap the script's contents in the gap between the two
opens and have it run with the agent's privilege (root/SYSTEM).

Three changes address this, matching the precedent already set for
auto-update installers (see "Reclaiming Downloaded Installer Binaries") where
they apply:

- **On Linux and macOS, scripts land in a directory the agent owns.** The
  scripts directory is now `<data directory>/scripts`
  (`/etc/rewst_remote_agent/<orgId>/scripts`,
  `/Library/Application Support/rewst_remote_agent/<orgId>/scripts`) instead
  of the shared system temp directory — a location an unprivileged local user
  cannot pre-create in the first place.

  **Windows deliberately keeps its historical location**,
  `C:\RewstRemoteAgent\scripts\<orgId>` (the system drive root, not under
  `ProgramData`), and does not follow this move. Some customers have their
  endpoint security software configured to whitelist exactly this path so the
  dynamically-written PowerShell scripts the agent executes here are not
  flagged or blocked as they run; relocating it would silently break command
  execution on those endpoints. It also was not the vulnerability described
  above to begin with — that depended on a shared, world-writable temp
  directory, and an unprivileged user cannot create a new top-level directory
  at the Windows system drive root under the OS's default ACLs.
- **Its permissions are re-asserted on every command, not only when first
  created.** `EnsureSecureDir` (`internal/utils/filesystem_unix.go`,
  `filesystem_windows.go`) runs before every command, not only the first, on
  all three platforms. On Linux and macOS it refuses to follow a symlink or
  non-directory planted at that path, reclaims ownership via `chown` if the
  directory belongs to another uid, and re-applies mode `0700` if it does not
  already have it — failing loud rather than proceeding if either correction
  itself fails. A directory that already has the right owner and mode is left
  untouched. On Windows, where there are no POSIX ownership/mode bits to
  re-assert, it only refuses a symlink or non-directory planted at that path.
- **The write-then-exec window is verified, not just trusted.** After the
  script file is written and closed, its contents are read back and compared
  byte-for-byte against what was just written; a mismatch aborts the command
  instead of executing whatever is now on disk. This is defense in depth on
  top of the directory hardening above — on Linux/macOS, with the directory
  locked to `0700` and owned by the agent's own account, no other local user
  can write into it at all, so the window this check exists for should never
  legitimately fire there.

**Proven end to end by** (sc-126322): the `hermetic-journal` e2e job, which has the stub broker lose the device's PUBACK so the message comes back with DUP on the next subscribe and asserts, from the engine's side, that the command ran once while the agent logged "Duplicate delivery acknowledged without execution"; then holds the single worker and queues more commands than the integration build's 20-entry journal takes, asserting the "accepted in memory only" Error and the "durable again" recovery each appear exactly once with every command still reported. The `hermetic-clock-step` job seeds a queued command and a current heartbeat, starts the agent with its journal clock 25 h ahead and asserts the command is replayed rather than expired, then 25 h behind and asserts the backward step is reported exactly once and the command still replays. The kill-and-replay direction is `test-hermetic`.

### Command Result Delivery

After a command runs, the agent posts its result back to the Rewst engine with
retry and exponential backoff (or, with `mqtt_results_topic`, publishes it to
your broker through the same retry and spool: see "Results over the broker").
If every in-line attempt fails (network error or
`5xx` across the whole retry budget), the result is **not dropped**:

- The failure is surfaced beyond the log with a best-effort `AgentPostbackFailed:<post_id>`
  plugin notification so monitoring can observe it.
- The result is written to a **bounded on-disk spool** (under the agent's data
  directory) and re-attempted on the next successful connection cycle. A
  transient engine outage therefore recovers automatically once connectivity
  returns, instead of losing the result.

The spool is bounded by count and age (the oldest/expired entries are evicted)
so it cannot grow without limit, and the flush is bound to the connection cycle
so it never blocks shutdown.

#### One undeliverable result never blocks the rest

A flush distinguishes two failures that look alike from a distance:

- **The engine is unreachable** — a transport error, or a connection that broke
  while the response was being read. Nothing behind this entry could be
  delivered either, so the flush stops and every remaining entry is retried on a
  later cycle. This costs the entry nothing: an outage is not the entry's fault
  and consumes none of its attempt budget.
- **The engine rejected this entry** — it answered with a `5xx`, or with a body
  that could not be parsed. The engine is plainly up, so the flush **passes over
  this entry and keeps going**; every entry behind it still gets its attempt.

The second case used to be read as the first. One result the engine consistently
rejected would pin the queue: the flush restarted from it every cycle, retried
it forever with no attempt bound, and the healthy results behind it were never
attempted until the age check discarded them — logged as `expired`, which reads
like stale-data cleanup rather than the delivery failure it was.

An entry that is rejected carries a **persisted attempt counter and last error**,
so its budget survives an agent restart. After **5 counted rejections** the entry
is abandoned: removed with the distinct reason `attempts_exhausted`, counted
separately, and surfaced with a best-effort `AgentPostbackAbandoned:<post_id>`
plugin notification — never silently reported as stale.

Rejections are counted **at most once every 10 minutes**. An engine that is
failing wholesale answers `5xx` for every entry, which at the HTTP layer is
indistinguishable from it rejecting each one specifically; without that spacing,
a flapping connection could spend an entry's whole budget in minutes and abandon
a result the engine would have accepted on recovery. Spacing bounds the budget in
time rather than in reconnects, so a result survives at least 40 minutes of a
wholesale outage however often the agent reconnects. It never delays the pass-over
itself — a rejected entry is skipped on every flush regardless; only the counting
is spaced.

#### Honouring `Retry-After`

When the engine is throttling - a `429`, or a `503` carrying a `Retry-After`
header - it is saying nothing about the result and everything about its own
load, and since sc-132997 the agent reads it that way. The header's value
(seconds or an HTTP date) is honoured on the next in-line attempt, floored at
the delay the backoff would have waited anyway and capped at the 64 s backoff
ceiling so a wrong or hostile value cannot hold a command worker for hours; a
`429` without the header waits the backoff. A budget that ends on a throttle
spools the result **with the engine's time on it**, and a flush that is
throttled stops without charging the entry an attempt (it is "the engine is
busy", not "the engine rejected this"), records the time on the entry and in
the health object (`spool.next_attempt_at`), waits it out and runs again
within the same connection cycle - so the result is delivered as soon as the
engine allows rather than on the next cycle, hours away, while no attempt
lands before the time it named, across reconnects and restarts alike. Before
this, the postback path never read the header: the fleet kept knocking on its
own jittered schedule through INC-39353 (2026-10-22, the engine throttling
under persistence delays), and a `429` with a JSON body was read as a final
refusal and the result dropped on the spot.

Drop reasons are counted separately (`expired`, `capacity`, `attempts_exhausted`,
`corrupt`) so a spool shedding entries under pressure is distinguishable in
diagnostics from one abandoning a result the engine refuses. Spool entry files
written by an older agent have no attempt counter; they are read as
never-attempted and delivered normally, not discarded.

The in-line retry budget is tunable per deployment:

| Config key | Default | Description |
|------------|---------|-------------|
| `postback_max_attempts` | `3` | Total postback attempts (including the first try) before the result is spooled. |
| `postback_base_retry_backoff_seconds` | `1` | Base delay for exponential backoff between attempts (`base * 2^(n-2)`). |

The per-attempt backoff is capped at **64s** (with up to ±25% jitter) regardless
of how high `postback_max_attempts` is raised, mirroring the reconnect backoff.
This keeps a wide retry window from overflowing into a busy-loop or blocking a
worker for days, so raising `postback_max_attempts` only ever adds more bounded
retry slots.

Both fall back to their defaults when omitted or set to a non-positive value, so
existing configurations are unaffected. Example snippet:

```json
{
  "postback_max_attempts": 6,
  "postback_base_retry_backoff_seconds": 2
}
```

**Proven end to end by** the `hermetic-postback-spool` e2e job (sc-126322): the stand-in engine's answers are scripted per `post_id` through `/_control/postback-responses`. A result the engine answers 5xx exhausts its in-line attempts, is spooled, and is delivered on a later connection cycle once the engine accepts it; a result the engine keeps rejecting is passed over each cycle while the entry spooled behind it is delivered, and is abandoned after its bounded attempts with `reason=attempts_exhausted` and the engine never having recorded it. The integration build spaces counted rejections one second apart instead of ten minutes (`spoolAttemptIntervalOverrideStr`) so the abandonment is observed within the job. The same job proves `Retry-After` (sc-132997): the engine answers a result `429` with `Retry-After: 20` three times - both in-line attempts and the first flush attempt - before accepting it, and the stand-in's record of when each attempt arrived must show every one at least 20 s after the one before.

### Staying Connected (SAS token renewal)

The agent authenticates to Azure IoT Hub with a short-lived SAS token, and the
hub forcibly disconnects a client the instant its token expires. To avoid a
forced disconnect on a fixed cadence, the agent mints a long-lived token and
proactively reconnects with a fresh one a safety margin **before** expiry. The
old connection is therefore never torn down by an expired token: the reconnect
is a routine, `Info`-level **`Renewing SAS token before expiry`** log line rather
than an `Error`-level `Connection lost`. An `Error` `Connection lost` now
reflects a genuine fault (network drop, broker-side disconnect), and reconnect
behavior for those real losses is unchanged.

Neither a renewal nor a lost connection interrupts a command that is running.
The command workers belong to the service, not to the connection cycle: when a
cycle ends they stop taking new work, finish (or time out on their own
per-command deadline) whatever they are executing, post the result back over
HTTP - which needs no broker connection - and exit once the queue they were
fed from is drained. Until sc-118039 every cycle end cancelled the workers, so
a routine renewal killed any command spanning it and reported it as failed
(or, since the command journal, as interrupted); with the default 24-hour token
that was once a day on every device. Only a service stop cancels a running
command, and a command cancelled that way is reported as `interrupted` by the
next start. While an outgoing pool finishes its last commands the next cycle's
pool is already receiving, so the live worker count can briefly reach twice
`worker_count`, never more.

| Config key | Default | Description |
|------------|---------|-------------|
| `sas_token_lifetime_hours` | `24` | Lifetime (in hours) of the Azure IoT Hub SAS token minted for each connection. |

The renewal margin is 10% of the lifetime, floored at 1 minute and capped at 15
minutes, so the token is used for almost its entire lifetime yet always refreshed
ahead of expiry. Falls back to the default when omitted or set to a non-positive
value. Example snippet:

```json
{
  "sas_token_lifetime_hours": 12
}
```

### Bounded MQTT Operations

Every MQTT operation in the connection cycle waits with a deadline, and the
subscribe wait is additionally interruptible by a service stop. Without that, a
broker which holds the connection open and answers keepalive pings but stops
responding to control packets — exactly what Azure IoT Hub does when it throttles
a device, and what a stateful firewall, VPN idle-timeout, captive portal, or
SD-WAN appliance that half-opens a connection produces — left the agent parked
mid-operation forever. It looked healthy (connected, keepalive fine, no errors
logged) while silently never subscribing, so every command sent to it was queued
at the broker and never ran, and a stop, upgrade, or uninstall hung until the
platform's stop deadline expired and force-killed the process.

With bounded waits, a broker in that state produces a clean, logged failure and a
normal reconnect instead:

- **Subscribe** — a SUBACK that does not arrive within the timeout is logged at
  `Error` as **`Failed to subscribe: timed out waiting for broker
  acknowledgement`** (with the timeout and elapsed wait), ends the cycle, and is
  retried on the reconnect backoff schedule. The backoff is deliberately **not**
  cleared, so a throttling broker gets progressively longer waits rather than
  being hammered. A stop arriving during the wait is honored immediately rather
  than after the timeout. A SUBACK that **refuses** the subscription (return
  code `0x80`) is handled the same way on every broker, IoT Hub included:
  `Failed to subscribe` with `the broker refused the subscription; check its
  access rules`, then the backoff. The MQTT library reports a refusal as a
  success, so before sc-149475 the agent logged `Subscribed to messages`,
  counted as online and confirmed a pending update while it could not receive
  a command.
- **Connect** — bounded as a backstop above paho's own connect timeout, and
  likewise stop-interruptible.
- **Unsubscribe (teardown)** — bounded by a short fixed timeout so total teardown
  stays inside the Windows SCM stop window and systemd's `TimeoutStopSec`.
  Exceeding it logs a `Warn` and proceeds to disconnect; against a black-holed
  connection an unbounded wait would otherwise block until keepalive plus ping
  timeout elapsed, which alone exceeds the Windows default.
- **Device-twin reported properties** — bounded so the informational version
  report cannot wedge the cycle before the agent has subscribed. Its failure
  stays non-fatal (`Warn`).

Because the service now always exits through its own teardown rather than being
force-killed, deferred cleanup still runs: temp script files are removed, and the
spooled-postback and plugin subprocesses are shut down rather than orphaned.

| Config key | Default | Description |
|------------|---------|-------------|
| `mqtt_connect_timeout_seconds` | `30` | Bounds a single MQTT connect attempt. |
| `mqtt_subscribe_timeout_seconds` | `30` | How long to wait for the broker's SUBACK before treating the connection attempt as failed. |

Both fall back to their defaults when omitted or set to a non-positive value, and
can also be set at install or update time with `--mqtt-connect-timeout-seconds`
and `--mqtt-subscribe-timeout-seconds`. The teardown-side timeouts (unsubscribe,
device-twin publish) are fixed constants rather than per-device knobs, because a
tunable value there could push total teardown past a platform stop deadline the
operator cannot see. Example snippet:

```json
{
  "mqtt_subscribe_timeout_seconds": 45
}
```

### Bounded Windows Service Stop (Windows only)

Update, install and uninstall all stop the running service first, and on Windows
that means asking the Service Control Manager to stop it and then waiting for the
service to report `Stopped`. That wait used to be unbounded: it polled the service
state every 250 ms forever. A service that never reaches `Stopped` — a wedged
agent process, or Windows itself holding the service in `StopPending` behind a
stuck operation — therefore hung the caller indefinitely. Because the auto-updater
runs unattended, the visible symptom was a device that went offline during a
routine update with no error logged anywhere, needing hands on the endpoint to
recover; an interactive uninstall simply hung with no output.

The wait is now bounded:

- The stop waits at most **5 minutes** for the service to reach `Stopped`. The
  bound is deliberately generous — it exists to catch a wedge, not to race a
  normal shutdown, so a healthy agent draining long-running commands is never cut
  short.
- A service observed in `StopPending` keeps being polled until the deadline, while
  a state the service cannot reach `Stopped` from fails immediately rather than
  burning the full deadline. `Running` and `StartPending` are treated as
  still-stopping, because the SCM can report the pre-stop state before the service
  thread picks the control up.
- Overrunning the deadline logs at `Error` and names the service, the deadline and
  the last observed state — for example `service rewst_agent_smith_<org> did not
  stop within 5m0s: last observed state StopPending` — so the reason an update
  aborted is visible in the log.
- Callers abort instead of proceeding as if the stop succeeded. **Update** does
  not overwrite the agent executable or the config file, since the old process may
  still hold the executable open, leaving the existing installation intact and the
  service recoverable. **Uninstall** does not delete the registration or any files
  out from under a live process, and logs plainly that nothing was removed.
  **Install** (`--config`) likewise aborts before deleting a pre-existing wedged
  service.

Recovery is the ordinary one: end the wedged agent process, start the service, and
re-run the update or uninstall. Linux and macOS are unaffected — their service
implementations do not use this polling loop.

### Reporting Stop Progress to the SCM (Windows only)

The bound above is the caller's side of a stop: how long the updater waits for the
service to report `Stopped`. The service's own side used to say nothing during that
wait. `windowsRunner.Execute` published `StartPending` at entry and `Running` once
the agent was up, but on receiving a stop control it only signalled its internal
stop channel and then published `Stopped` after the agent had finished shutting
down — so the service went from `Running` straight to `Stopped` with a silent gap
in between.

Windows reads that silence as a hang. The Service Control Manager expects a
stopping service to acknowledge the control with `StopPending` and then keep
showing progress — an incremented `CheckPoint` within the `WaitHint` the service
published — and a service that goes quiet is logged as not responding (events 7009
and 7043), with `services.msc` or `net stop` reporting failure. The gap is not
short: the agent's shutdown drains in-flight command workers, each of which an
operator can let run for as long as `command_timeout_seconds` (30 minutes by
default), and then waits on plugin shutdown. A stop, restart, auto-update or
uninstall issued while a long command was in flight therefore looked like a wedged
service for its whole duration, even though the agent was following its own bounded
shutdown sequence correctly — enough to trigger alerting or an external forced kill
mid-update.

The service now reports its progress:

- The stop control is acknowledged **immediately**, before the agent starts
  draining: `StopPending` with `CheckPoint` 1 and a `WaitHint` of 30 seconds.
- While the shutdown runs, `StopPending` is republished every **10 seconds** with
  an incremented `CheckPoint`, for as long as the shutdown takes. The `WaitHint` is
  three times the checkpoint interval, so a merely late checkpoint on a busy
  endpoint does not read as a wedge either.
- `Stopped` is still published exactly once, after the agent's shutdown returns,
  and is always the last status sent. All of the service's status updates now go
  through one reporter that enforces the order the SCM expects: nothing is
  published after `Stopped` — so a checkpoint that wakes up late can neither
  contradict the terminal status nor block on a channel the SCM has stopped
  reading — and `Running` is dropped once a stop has been acknowledged, which
  matters for a stop issued while the agent is still starting up.

The caller-side wait is unchanged — this fixes what the service reports *during*
that wait, not the wait itself — and a shutdown that genuinely wedges still fails
the same way, on the same 5-minute bound, with the same error.

### Bounded Service and Host-Info Shell-Outs (macOS, Linux, Windows)

The Windows service `Stop()` wait above bounds one path to a wedged OS-level
tool. Several adjacent shell-outs used to have no bound at all: `launchctl` on
macOS, `systemctl` on Linux, and `sc query` / `dsregcmd` / the WMI queries
PowerShell issues on Windows host-info gathering. A D-Bus stall, launchd in a
bad state, or a broken WMI repository — a known real-world failure mode,
especially on domain controllers — blocked install, update, uninstall and
config generation indefinitely, the same failure class already fixed for
`Stop()`, just left open here.

Every one of these commands is now run with `exec.CommandContext` under a
bounded, documented timeout:

- **macOS** (`internal/service/service_darwin.go`): every `launchctl`
  invocation (`load`, `start`, `stop`, `unload`, `print`) is bounded by
  `launchctlTimeout`, **5 minutes** — the same bound as the Windows service
  stop wait, generous enough to never cut off a legitimate stop.
- **Linux** (`internal/service/service_linux.go`): every `systemctl`
  invocation (`start`, `stop`, `enable`, `disable`, `is-active`, `is-enabled`,
  `daemon-reload`) is bounded by `systemctlTimeout`, also **5 minutes**.
- **Windows** (`internal/agent/host_windows.go`): the WMI queries behind
  `ADDomain`/`IsADDomainController`, the `sc query` calls behind
  `IsEntraConnectServer`, and the `dsregcmd /status` call behind `EntraDomain`
  are each bounded by `hostCommandTimeout`, **30 seconds** — these normally
  complete in well under a second, and the caller-supplied context passed in
  from `config.go`/`update.go` carries no deadline of its own, so the bound has
  to be enforced internally rather than relied on from the caller.
- **Every platform** (`internal/agent/sysinfo_bound.go`, sc-129668): the
  system-info queries behind the `SystemInfoProvider` — host platform, CPU
  model and total memory, which gopsutil answers through WMI on Windows and
  sysctl / procfs elsewhere — run under the caller's context additionally
  bounded by the same `hostCommandTimeout`, passed to gopsutil's
  `*WithContext` variants. They used to be called with no context at all, and
  on Windows gopsutil then applied its own **3-second** WMI timeout: a cold
  runner or a domain controller with a slow WMI repository missed that window
  and the whole install aborted with a bare `failed to read paths: context
  deadline exceeded`, unretried (e2e run 39675626921, 2026-10-21), while the
  agent's own policy for the adjacent shell-outs was to wait 30 seconds. The
  deadline on the context is what disables gopsutil's default, so a query
  that outlives the bound now fails with an error naming the query and the
  bound (`host platform query timed out after 30s`), and the bound and its
  `-ldflags` override (`hostCommandTimeoutOverrideStr`) now exist on all
  three platforms rather than in the Windows build alone.

A command that exceeds its bound is killed and returns an error naming the
command and its arguments (for example `systemctl stop rewst_agent_smith_<org>
timed out after 5m0s: ...`), which callers treat the same as any other failure
from that command — an install/update/uninstall aborts without writing or
deleting anything, and host-info gathering logs the field as unavailable
(`NewHostInfo` already warns per-field and continues) rather than blocking the
rest of the flow.

**One service-manager query path (sc-132999).** `--diagnostic` used to ask
the service manager its own way: the installed-agent scan parsed `systemctl
show`, `launchctl print` or `sc query` itself, the Windows SCM fallback scan
parsed `sc query type= service state= all`, and the bundle's `service.txt`
ran `systemctl status`/`show`, `launchctl print` or `sc queryex`/`qc` - three
copies of the argument lists, the parsing and the bounds beside the service
package's own, so a fix to one (a timeout, the `WaitDelay` that abandons a
descendant holding the pipe, a new `launchctl` output format) had to be made
three times, and the menu's RUNNING/STOPPED marker could disagree with the
`IsActive` the install paths trust. The service package now answers every
question once: `Service.Status(ctx)` returns the state classified
(`running`, `stopped`, `pending`, `paused`, `unknown`) with the manager's own
words beside it (systemd's `ActiveState (SubState)`, launchd's state line,
the SCM's state name), `Service.Describe(ctx)` returns the manager's verbose
account (what `service.txt` holds), `IsActive` is `Status` on every platform,
and the Windows manager implements `service.ServiceLister` for the fallback
scan's enumeration through the SCM API rather than `sc.exe`. Every `launchctl`
and `systemctl` call runs through one helper that applies the platform's
timeout, the caller's context deadline and the `WaitDelay`; the Windows
queries are SCM RPCs with no deadline of their own, so `Status` and
`Describe` run them under the caller's context and abandon one that outlives
it with an error naming the query. The diagnostic passes a 30-second
deadline (`diagnosticQueryTimeout`) to each of its queries, since an
interactive check or a bundle should not wait the install paths' five
minutes, and its Service Status line now shows the manager's words when they
say more than the classification (`RUNNING: active (running)`,
`PENDING: StopPending`). `cmd/agent_smith/diagnostic_scanner_*.go` and the
former `bundle_service_*.go` carry no exec code any more.

`IsEntraConnectServer` is the one host-info field that shells out more than
once: it probes four candidate service names in sequence. Each probe was
originally given its own fresh `hostCommandTimeout`, which made the bound on
the *field* four times the documented bound — two minutes against a wedged
Service Control Manager — and, worse, a probe killed by its deadline was
treated exactly like a probe that came back "service does not exist", so the
check moved on to the next name and ultimately returned `false` with no error.
A timeout was silently reported as "this host is not an Entra Connect server".

Both are fixed:

- **One shared budget for the whole check.** `IsEntraConnectServer` derives a
  single `hostCommandTimeout` context up front and runs all four `sc query`
  calls under it, so the field is bounded by 30 seconds no matter how many
  names are probed.
- **A timeout aborts the check with an error.** A failed probe with the shared
  budget expired (or the caller canceled) says nothing about whether the
  service exists, and every remaining name would fail the same way, so the
  check returns an error naming the service and the bound
  (`sc query "ADSync" timed out after 30s: ...`) instead of a made-up `false`.
  `NewHostInfo` logs it as an unavailable field and keeps the rest of the host
  info, the same as any other per-field failure.

This bound matters on the `get_installation` path in particular. That request
is handled by a worker out of the small MQTT command-processing pool, and it is
*not* covered by the per-command execution timeout described in "Bounding
per-command execution time" — that bound applies to the interpreter's own
command execution, not to host-info gathering. Before this fix a wedged SCM
occupied the worker for as long as it stayed wedged; with enough concurrent
`get_installation` requests that degrades or stalls command execution on the
device, the same failure the per-command timeout was introduced to prevent.

All three timeouts are overridable via `-ldflags` for integration testing —
`service.launchctlTimeoutOverrideStr`, `service.systemctlTimeoutOverrideStr`,
and `agent.hostCommandTimeoutOverrideStr` — the same mechanism
`stopTimeoutOverrideStr` uses for the Windows service stop wait, so a wedged
command can be observed aborting in seconds rather than the production bound.

### Bounded, Non-Fatal Syslog Forwarding

With `use_syslog` enabled, every log line the agent writes is also forwarded to
the system logger by shelling out to `logger` (`internal/syslog/syslog_unix.go`).
That forward happens **synchronously inside the writer hclog holds**, so it runs
on whatever goroutine is logging — the MQTT client, a command worker, the plugin
supervisor. It used to be an unbounded `exec.Command(...).Run()`, and it used to
return early on failure:

- **A hung `logger` froze the logging goroutine forever.** A syslog daemon in a
  bad state, or `logger` blocked writing to `/dev/log`, had no timeout to
  recover from — the same failure class as the unbounded `systemctl`/`launchctl`
  shell-outs above, but reachable from every subsystem, since every subsystem
  logs.
- **A failed `logger` deleted the line from the on-disk log too.** The write
  returned `(0, err)` before ever reaching the log file, so a transient hiccup
  (daemon restart, missing `logger` binary) punched a hole in the file operators
  read *afterwards* — precisely at the moments something is already going wrong
  and the on-disk log most needs to be complete.

Both are fixed, and the fix has three parts:

- **Each `logger` call is bounded.** It runs under `exec.CommandContext` with a
  **5 second** timeout (`syslogCommandTimeout`), enormously generous for a
  one-shot that normally finishes in milliseconds. As with the interpreter's
  per-command timeout, expiry kills the whole process group, not just `logger`
  itself: a surviving descendant inherits the output pipe and would keep
  `cmd.Wait` blocked, leaving the call hung despite the deadline. The group kill
  reaches that descendant only while it stays in the group, so the command also
  carries a **1 second** `WaitDelay`: a descendant that calls `setsid`, or is
  re-homed by an init system, escapes the group still holding the pipe, and
  without that backstop `Wait` would block forever — the same permanent freeze,
  reached through the pipe rather than through the process.
- **The on-disk write always happens.** The syslog forward is best effort and
  its outcome never propagates: `Write` returns the log file write's `(n, err)`,
  so a genuine file error still surfaces to hclog while a syslog failure never
  costs the log file a line. This is the "counted, not fatal" treatment plugin
  notify failures get — hclog cannot react to a writer error beyond discarding
  the line, so surfacing one buys nothing and loses the record.
- **A degraded daemon is not paid for on every line.** Bounding one call is not
  enough when `logger` runs once per log line: at 5 seconds each, with hclog
  serializing writers, all agent logging would crawl. After a failed or timed-out
  call the agent stops shelling out for `syslogSuppressWindow` (**1 minute**) and
  then lets one line through as a probe, so a wedged daemon costs at most one
  timeout per minute while the log file keeps every line at full speed.

Forwarding failures are not silent. The transition into failing and the
transition back to healthy are each recorded once, in hclog's own line format,
in the log file itself:

```
2026-01-01T00:00:00.000+0000 [WARN]  rewst_agent_smith_<org>: syslog forwarding failed, suppressing it for 1m0s (log lines still reach this file): logger -p daemon.info -t rewst_agent_smith_<org> timed out after 5s:
2026-01-01T00:01:00.000+0000 [WARN]  rewst_agent_smith_<org>: syslog forwarding recovered after 1 failure(s); 128 line(s) reached this log only
```

Nothing is written in between, so a syslog outage lasting hours cannot flood the
log file it is, at that point, the only copy of.

**Windows (sc-133002).** The event-log writer (`internal/syslog/syslog_windows.go`)
now keeps the same contract. Its `Write` had always ignored a failed
`ReportEvent` and written the file, but its constructor did not: it registered
the event source up front — read the `EventLog\Application\<service>` registry
key, install it when missing, `RegisterEventSource` — and returned an error when
any of the three failed, and the service then exited with `LogFileError` before
it had logged a single line. That is the signature the Windows `live-lifecycle`
smoke showed every few runs: after `--update --syslog` the service restarted,
the log file stayed empty (no "Agent Smith started", no "Subscribed"), the
commands came back 408 and a re-run passed, with the actual failure recorded
nowhere. The source is now opened on the first write, and a failure at any of
the three steps — or a `ReportEvent` that fails through a handle the EventLog
service no longer honours — is handled exactly like a failed `logger` call: the
line reaches the file, the error is recorded there once (`event log forwarding
failed, suppressing it for 1m0s (log lines still reach this file): register
event source rewst_agent_smith_<org>: ...`), forwarding is suppressed for
`syslogSuppressWindow`, and the next line after the window retries the
registration from the start (a failed report drops the handle first, since a
stale handle cannot recover by being reused). An install refused because the
key already exists — it appeared between the read and the install, another
agent process registering the same service — is treated as registered. The
suppression state machine is one type (`forwardHealth` in
`internal/syslog/syslog.go`) shared by both writers, with an injectable clock
because Go's monotonic clock on Windows advances at the clock-interrupt rate
and a test waiting for a real window to elapse is not deterministic there.
`runService` additionally logs the error before it returns `LogFileError`, so
if a syslog writer ever refuses to open again the file says why.

**Windows: a failed registration costs a second, not the lines (sc-139470).**
On 2026-11-24 the Windows `live-lifecycle` smoke failed at "Check syslog for
command completed": `RegisterEventSource` was denied (`Access is denied.`) 40 ms
after the restarted service had installed the source's registry key on a
fresh runner, forwarding was suppressed for the whole minute, the agent went
idle after the command, and nothing probed before the assertion gave up. The
log file had every line; the event log had none of them. The writer now
handles that failure as one it expects to clear:

- **The note says what failed.** It names the step - `read the source key`,
  `install the source key`, `RegisterEventSource` or `ReportEvent` - with the
  Win32 error code, and for a failed `RegisterEventSource` whether this process
  installed the source key (and how long before) or found it already there.
- **The retry comes a second later**, doubling to the minute (1 s, 2 s, 4 s, ...
  60 s). Linux and macOS keep their flat minute: each attempt there can cost a
  5 s `logger` timeout, while on Windows it is one RPC to the EventLog service.
- **Skipped lines are held and replayed.** The last 256 lines or 64 KiB the
  suppression skips are held, and replayed in order - marked
  `[replayed; logged at <time>]`, since the event log stamps them with the
  replay's time - ahead of the line that finds forwarding working again, or by
  a timer at the retry when the agent logs nothing (it was idle in the smoke).
  The recovery note counts what was replayed and what fell out of the buffer;
  closing the writer with lines still held says so too.
- **A line the event log refuses is cut, not failed.** `ReportEvent` takes at
  most 31,839 UTF-16 code units per string and no NUL characters; a longer line
  used to fail the report and suppress forwarding, and held, it would have
  failed every replay. It is cut (`[truncated]`), and NULs are replaced.

```
2026-11-24T00:56:32.045Z [WARN]  RewstRemoteAgent_<org>: event log forwarding failed; retrying in 1s, backing off to 1m0s, and holding the lines it skips for replay (the last 256 lines or 64 KiB); every line still reaches this file: RegisterEventSource RewstRemoteAgent_<org>: Access is denied. (Win32 error 5); this process installed the source key 40ms earlier
2026-11-24T00:56:33.103Z [WARN]  RewstRemoteAgent_<org>: event log forwarding recovered after 1 failure(s) over 1.058s; replayed 6 held line(s), 0 fell out of the buffer and reached this log only
```

The cause itself is not settled. The obvious suspect - the agent opening the
source in the same breath as installing its key, which .NET's documentation
warns can fail until the EventLog service refreshes its list of sources - did
not reproduce: on `windows-latest`, a test process that installed a fresh key
and opened it at once was never denied in 200 tries. The failure ran as the
LocalSystem service right after a restart, so `TestEventLogForwarding` in
`test/e2e` (part of `e2e-go`) now does exactly that: it restarts the installed
service 12 times, removing the source key before every other start so that
start is a first registration, asserts every start's "Agent Smith started"
reaches the Application log, and logs any failure note with the EventLog
service's state, the logs that hold a key for the source, that key's values
and security descriptor, and the Application log's channel access.
`hermetic-runtime-settings` gates it on every platform: it turns `syslog` on
through the device twin - on Windows that is the source's first registration,
by the running service - and asserts the next command's "Command completed"
reaches the system log.

Separately, the severity mapping was wrong on **all three** platforms. Each
writer matched the level bracket in the formatted line itself, and all three
looked for `[WARNING]` — a spelling hclog never emits; it writes `[WARN] `. Every
agent warning was therefore forwarded as `daemon.info` on Linux/macOS and as an
informational event-log entry on Windows. The classification now lives once in
`internal/syslog/syslog.go` (`levelForLine`, which accepts both spellings) and
each platform only maps it onto its own sink, so the three writers cannot drift
apart again.

Because Linux and macOS differed only in whether the source is repeated in the
message body (macOS' unified logging does not surface `logger -t` the way
`syslogd` does), the two byte-identical implementations were collapsed into one
`syslog_unix.go`; `syslog_linux.go` and `syslog_darwin.go` now hold just that
per-platform `syslogMessage` formatting.

### Waiting for the Old Agent Process to Exit

Stopping the service is not the same as the old agent process being gone. Install,
update and uninstall used to bridge that gap with a fixed `time.Sleep` of five
seconds and then act regardless — overwriting the agent executable, or deleting
the installation directory. On a loaded endpoint the old process is frequently
still alive at the five second mark, because its shutdown legitimately drains the
commands in flight, tears down MQTT and kills its plugin subprocesses one at a
time. Windows then refuses to replace a running image, so the update failed with
a sharing violation *after* the service was already stopped, leaving the device
offline until someone intervened. Uninstall had the mirror-image problem: files
deleted out from under a live process, leaving an installation that neither ran
nor reinstalled.

Nothing is written or deleted now until the process is observed to be gone:

- The wait polls three **real signals**, all of which must clear: the service
  manager no longer reports the service active, no running process is executing
  the agent binary, and the executable is no longer held open as a running image
  (a sharing violation on Windows, `ETXTBSY` on Linux). The three overlap on
  purpose — the file signal is what actually blocks the write on Windows, but
  macOS permits writing to a running image, and a service manager can report a
  service stopped while its process is still winding down. An elapsed poll
  interval is never by itself treated as evidence of anything.
- It **returns as soon as the process is gone**, so a healthy update is faster
  than the unconditional five second sleep it replaces, not slower.
- It is bounded by a documented **2 minute** deadline, sized for a slow but
  legitimate shutdown (many workers, long-running commands, several plugin
  subprocesses). Overrunning it logs at `Error` what was still outstanding and for
  how long, and the caller aborts rather than proceeding.
- **Update** aborts before writing anything and leaves the installation fully
  intact, then **restarts the service it stopped** so a failed update never leaves
  the endpoint silently offline. **Uninstall** aborts before deleting the
  registration or any files, and logs that nothing was removed. **Install**
  (`--config`) aborts before deleting the existing registration and restarts the
  service it stopped.
- A probe that cannot run at all (a restrictive ACL, a process table that cannot
  be enumerated) is logged once at `Warn` and the remaining signals are used. A
  probe failure is not evidence a process is alive, and must not wedge every
  update on an endpoint where it can never succeed.

The agent executable and the config file are also written **atomically and
durably** — through `utils.WriteFileAtomic`, the same helper the command journal
and the postback spool use: a temporary file in the destination directory,
fsynced, then renamed into place, then the directory fsynced. An interrupted or
failed write therefore leaves the previous file byte-identical rather than
truncated, and a host that loses power right after an update has either the old
binary or the complete new one on disk: the endpoint keeps running an agent
instead of a binary that cannot start.

### Completing Uninstall When a Directory Cannot Be Removed

Uninstall removes three directories: the org's data directory, its program
directory, and its scripts directory. It used to remove them sequentially and
return on the first `RemoveAll` failure, after the service registration had
already been deleted. A single locked file — an AV scanner mid-scan, a stale
open handle on Windows, both routine during uninstall — therefore orphaned every
directory behind the one that failed, potentially tens of megabytes, with no
service registration left to retry the uninstall cleanly through.

Every directory is now attempted **independently**:

- A failure on one directory is logged with its path and the removal moves on to
  the next, so the directories that *can* be removed always are.
- The failures are reported together at the end, at `Error`, **naming every path
  that survived** (`failed_directories`, plus `failed_count` of
  `attempted_count`), so whoever picks up the cleanup does not have to guess
  which directories were reached. A clean uninstall logs `Uninstall completed`.
- The order stays data, program, scripts. On Linux and macOS the scripts
  directory lives *inside* the data directory, so removing the data directory
  normally takes it along and the later attempt is a no-op (`RemoveAll` on a
  missing path succeeds); when the data directory removal fails, that separate
  attempt is a second, narrower chance to reclaim the scripts underneath it.

This applies only to removing the installed files. Everything before that — a
service that will not stop, an agent process that will not exit, a registration
that cannot be deleted — still aborts the uninstall with nothing removed, since
those failures mean the agent may still be running (see "Waiting for the Old
Agent Process to Exit" above).

The integration suite exercises this end to end on Windows: a fixture holds an
exclusive handle (no `FILE_SHARE_DELETE`) on a file it plants inside the program
directory, then runs a real uninstall against a real installed service and
asserts the data and scripts directories are gone, the registration is gone, the
program directory is still there, and the summary line names it. Windows only,
because that is the only platform where the failure exists — an open handle does
not block `unlink` on Linux or macOS, so there is no equivalent fixture to build;
the platform-independent half (every directory attempted, every failed path
reported) is covered by unit tests on all three. The handle is taken on a planted
file rather than on the agent executable on purpose: holding the executable open
would make the process-exit wait conclude the old agent is still running and
abort before removing anything, which is the different scenario above.

### Surviving Its Own systemd Stop (Linux)

The `--update` helper that an auto-update spawns has to stop the running
service before it can replace the binary and start it again. On Linux that
service runs as a systemd unit, and systemd's default `KillMode=control-group`
tears down every process in the unit's cgroup — not just its main process —
when the unit is stopped. The helper is launched as a child of the running
service, so without intervention it inherits that cgroup: the moment it calls
`systemctl stop` on its own unit, systemd kills the helper along with the
service it just asked to stop, mid-update. The service is left stopped, the
binary and config were never touched, and — because the kill is a signal, not
a normal return — the helper's own deferred recovery never runs either.
`Restart=always` does not help: the unit was stopped by an explicit
`systemctl stop`, which systemd treats as a clean, intentional exit, not the
unexpected one `Restart=` reacts to.

The helper now runs inside its own transient systemd **scope**
(`systemd-run --scope --collect`) rather than as a plain child process, so it
is never a member of the unit's cgroup in the first place. Stopping the unit
it was launched from tears down only that unit's cgroup; the helper's scope is
untouched, so it survives to replace the binary, update the config, and start
the service again — the same flow already used on Windows and macOS. macOS
needed no equivalent change: launchd tears down a stopped job by BSD process
group (`killpg`), and the `Setsid` the helper already sets moves it into a new
process group, which is enough to escape that teardown. Linux's cgroup-based
`KillMode` is inherited across `fork()` and untouched by `setsid()`, so the
same call that protects the helper on macOS does not protect it on Linux.

### Reporting the Agent Version

`internal/version.Version` is the release tag stamped by the build script (`v1.5.7`), and its default is `v0.0.0` — the same shape — so a plain `go build` or `go test` binary differs from a release only in the number. The bare number that the `x-rewst-agent-smith-version` header and the `AGENT_SMITH_VERSION` variable in every command script have always carried comes from `version.Number()`, which strips a leading `v` only when one is present and returns `0.0.0` for an empty stamp instead of panicking. Before this, both call sites sliced `Version[1:]` against a bare `0.0.0` default, so every developer and CI build reported `.0.0`, an empty `-X` injection would have panicked on the first HTTP request (the config fetch during install), and the only test of the header derived its expectation from the same `Version[1:]` expression and therefore could not fail. The device twin's `agent_version`, the startup log line and `--diagnostic` intentionally keep the tag form; that difference is documented at each call site.

### Fleet Health in the Device Twin

The device twin's reported properties used to carry one field, `agent_version`,
published once per connection cycle. Everything else the agent knew about its
own condition stayed in the log file on the endpoint, so a device whose results
were piling up in the postback spool, whose command journal had degraded to
in-memory acceptance, or whose notification plugin was crash-looping was
invisible from Rewst until a customer noticed. Since sc-129687 the agent also
reports a `health` object, assembled from the counters it already keeps. With
your own MQTT broker there is no twin: the same object is in the retained
message on `mqtt_reported_topic` (sc-143992, see "State and presence over the
broker").

```json
"health": {
  "reported_at": "2026-10-26T12:00:00Z",
  "uptime_seconds": 86400,
  "connected_at": "2026-10-26T11:59:58Z",
  "last_connection_error": "",
  "journal":  { "pending": 0, "degraded": false, "expired_total": 0, "interrupted_total": 0 },
  "spool":    { "entries": 0, "dropped_expired": 0, "dropped_capacity": 0, "dropped_attempts": 0, "dropped_corrupt": 0 },
  "plugins":  [ { "name": "teams", "restarts": 0, "notify_failures": 0, "notify_timeouts": 0 } ],
  "commands": { "executing": 0, "completed_total": 12, "timed_out_total": 0, "failed_total": 0, "cancelled_total": 0 },
  "process":  { "rss_bytes": 31457280, "cpu_seconds": 41.27, "goroutines": 38, "threads": 14, "open_files": 19 },
  "update":   { "available": true, "version": "v1.11.0", "window": "22:00-04:00",
                "window_opens_at": "2026-11-20T22:00:00+08:00", "checked_at": "2026-11-20T06:12:09Z" },
  "last_update": { "from": "v1.10.0", "to": "v1.10.1", "at": "2026-11-18T22:03:41Z", "outcome": "updated", "trigger": "auto" },
  "certificates": [ { "subject": "CN=Results CA", "role": "postback_ca", "not_after": "2027-03-01T00:00:00Z", "expired": false } ]
}
```

Every counter is **since process start**; a restart resets them, which is
stated here rather than papered over by persisting them. `journal.pending` is
the number of accepted commands not yet finished, `journal.degraded` is true
while the journal is failing writes (the once-per-transition Error in the log),
`spool.entries` is the number of results waiting for the engine and the
`dropped_*` counters are the spool's documented drop reasons (and
`spool.next_attempt_at`, present only while the engine's last throttle holds
the flush, is the time before which it will not try again, sc-132997),
`plugins` mirrors
the supervision counters per configured plugin, `commands.completed_total`
counts commands that ran to their own end whatever their exit code,
`commands.timed_out_total` those killed at the per-command deadline,
`commands.failed_total` those that could not be run at all (the script could
not be written or verified, the shell could not be started),
`commands.cancelled_total` those a cancel request stopped, running or before
they started (sc-132990, see "Cancelling a command"), and
`last_connection_error` is the reason the last connection was lost (empty when
none since start). A command cut short by the service stopping is counted by
none of the four: the journal replay reports it to the engine as
`interrupted`, and counting it as completed here would have the twin
contradict that (sc-130762).

`process` (sc-132992) is what the agent process itself costs the endpoint at
the time of the report, so a leak shows as a number climbing in Rewst before
a customer reports a slow machine:

| Field | Meaning |
|---|---|
| `rss_bytes` | Resident memory (the working set on Windows) |
| `cpu_seconds` | User plus system CPU time since the process started, to the hundredth of a second |
| `goroutines` | Goroutines running in the agent: a supervisor or writer that leaks one per event shows here first |
| `threads` | Operating-system threads |
| `open_files` | Open file descriptors, Linux and macOS only (counted from `/dev/fd`) |
| `handles` | Open handles, Windows only (`GetProcessHandleCount`) |

The values are sampled with every report, under the same 30-second bound as
the host-info queries (`hostCommandTimeout`), shared by all of them and
abandoning a query that does not answer in time, so a stalled sample cannot
hold the health loop. A query that fails or overruns leaves its field zero and
logs one Debug line, and never stops the publish. Unlike the counters above,
`process` never causes a publish on its own: it moves on every sample, so it
is set aside with the clock fields when the reporter decides whether anything
changed, and rides along on the next publish something else causes (a counter
moving, a reconnect, a command's heartbeat). On an idle agent the twin can
therefore show the usage from the last such publish; the `reported_at` beside
it says when that was. `--diagnostic`'s Fleet Health section prints it as
`process: rss_bytes=... cpu_seconds=... goroutines=... threads=...
open_files=...` (or `handles=`), and the support bundle carries it in both
`diagnostic.txt` and `health.json`.

`update` (sc-132993) is what the auto-updater last learned. `available` says
whether the release its channel points at is newer than the agent, and
`version` names that release. `window` is the update window in effect, and
`window_opens_at` is present only while a newer release waits for the window.
`checked_at` is when the last check answered. The object is absent until a
check has run and no window is set. A newer release appearing, or the wait
starting or ending, is a change the reporter publishes; `checked_at` moving
alone is not, like the other clock fields. See "Auto-Update Maintenance
Window". `--diagnostic`'s Fleet Health prints it as `update: available=...
version=... window="..." waiting until ... checked_at=...`. `skipped: true`
marks a release an auto-update to was rolled back from, which is not installed
again (sc-132989).

`last_update` (sc-132989) is how the last verified update ended: the versions
on both sides (`from`, `to`), when it reached its outcome (`at`), and the
`outcome` itself - `pending` while the update helper waits for the new release
to subscribe, `updated` once it has, `rolled_back` when the helper reinstalled
the previous release, `rollback_failed` when it could not - with the `reason`
for a rollback, and what started the update: `trigger` is `auto` for the
auto-updater and `manual` for `--update --verify-update` (sc-141247; absent in
a record an older release wrote). It is absent until a verified update has
been recorded on the endpoint, and a change to it is a change the reporter
publishes. See "Rolling back a failed update". `--diagnostic`'s Fleet Health
prints it as `last update: <from> -> <to> outcome=... trigger=... at=...
reason="..."`.

`certificates` (sc-143994) lists the client and CA certificates in the
configuration, as "Certificate expiry" (under "Or: your own MQTT broker")
describes: each one's `subject`, its `role`, its `not_after` (RFC 3339, UTC)
and whether it has `expired`, plus `not_yet_valid: true` while its validity
has not begun by the agent's clock. The `client`, `client_intermediate` and
`broker_ca` entries appear **only with a generic broker** (`"broker":
"mqtt"`), whose state is on `mqtt_reported_topic`; a `postback_ca` entry
appears on either broker, IoT Hub's twin included, while results are posted
over HTTPS. The list is always sent, `[]` when there is no certificate, so
the twin, which merges what it is sent, drops a list an earlier configuration
left there. It changes only when an entry does - a certificate expiring, or
its validity beginning - which the reporter publishes once; the days left are
the reader's to count from `not_after`, so the days passing publish nothing
and leave `health.json` alone. `--diagnostic`'s Fleet Health prints how many
the last report listed and the one that expires first, its days counted when
the diagnostic runs: `certificates: 1, the earliest: postback CA certificate
CN=Results CA expires 2027-03-01T00:00:00Z (in 73 days)`.

The object is published after every successful subscribe and then re-checked
every `health_report_interval_seconds` (default 60; `--health-report-interval-seconds`
at install or `--update`, or the device twin's key while the agent runs,
sc-132991) on its own ticker for the life of the connection: it
is re-published only when something other than the clock changed since the
last publish, whichever publish that was, so a burst of drops or plugin
restarts becomes at most one twin update per interval, well inside IoT Hub's
twin allowance. The publish runs off the connection path with the usual
bounded wait, and a failure is a Warn: the twin is informational and can never
affect command handling. The service also leaves the last object it published
in `<data directory>/health.json`, which `--diagnostic` shows under "Fleet
Health" so what the machine says can be compared with what Rewst sees; the
file is rewritten only when the health object, the set of running commands or
a running command's last output line changed (sc-133003), not on every
heartbeat.

The PATCH is published at QoS 0 and the agent does not subscribe to the
hub's `$iothub/twin/res/#` responses, so a PATCH the hub rejects (a throttled
device, a reported-properties document over the 32 KB limit) is recorded as
published and the change is re-sent only when a later counter moves or the
next connection re-publishes everything. The per-device PATCH rate is bounded
by the health interval, the heartbeat interval while a command runs, and one
clearing publish per command that finishes with nothing else running, which
keeps a device far inside the hub's twin-update throttle.

**Proven end to end by** the stub broker, which keeps every reported-properties
PATCH per device and serves the merged result at
`/_control/devices/{id}/twin`: `hermetic-journal` asserts `health.journal.degraded`
is true while the journal is full and false again after it recovers, and
`hermetic-postback-spool` asserts `health.spool.dropped_attempts` is 1 after
the abandonment. `hermetic-fleet-health` (sc-131253) asserts the command
counters - two quick commands make `commands.completed_total` 2, a command
killed by a timeout lowered through the twin makes `commands.timed_out_total`
1 and leaves `completed_total` at 2, a command cancelled mid-run makes
`commands.cancelled_total` 1 (sc-132990) - that `journal.interrupted_total` is 1
after the service was restarted under a running command, that
`health.process.rss_bytes` is at least 4 MiB on every platform (sc-132992), and
that `--diagnostic`'s Fleet Health section, run with its menu piped in, shows
the same counters, the process line and no command in flight.

#### Progress heartbeats for running commands

A command used to report nothing until it finished or hit its
`command_timeout_seconds` (30 minutes by default): for a long installer or a
script that had hung, Rewst and the operator saw the same silence and could
not tell "still working, output growing" from "stuck". Since sc-129689 the
twin also carries the running commands:

```json
"commands": {
  "in_flight": [
    { "post_id": "019a...", "started_at": "2026-10-26T12:00:00Z", "elapsed_seconds": 95,
      "stdout_bytes": 20480, "stderr_bytes": 0, "last_output_line": "Installing package 12 of 40" }
  ]
}
```

The byte counts are bytes *produced*, so they keep growing past the
`max_output_bytes` ceiling; `last_output_line` is the last non-empty line of
standard output (standard error when stdout has none), truncated to its last
256 bytes on a character boundary. The line is tracked from every byte the
command writes as it is written - not read back from the bounded buffer - so
it keeps moving after the output ceiling is reached, a progress bar redrawn
with bare carriage returns reports its latest frame, and reading it never
scans the buffer under the lock the output copier needs (sc-130762).

While anything is running the object is republished every
`command_heartbeat_seconds` (default 30; `--command-heartbeat-seconds`, or
the device twin's key while the agent runs, sc-132991) on its own ticker by the same reporter that publishes the fleet health - one
PATCH carries both, so the two can never race. The `commands` object is sent
on *every* publish, empty when nothing runs, so the list a previous process
left in the twin is overwritten by the next connection rather than surviving
a restart as a phantom entry. A command finishing wakes the reporter the
moment its entry disappears (before the result postback and its retries),
and the wake-up publishes the clearing update at once when nothing else is
running; a completion beside other running commands waits for the heartbeat,
so with several workers a stream of short commands next to a long one cannot
publish faster than the heartbeat. Publishes are spaced at least a second
apart: a tick inside that floor is skipped (the next one comes), a wake-up
inside it is deferred to the end of the floor rather than dropped. After a
failed publish the wake-ups are held until a tick succeeds, so a broker that
has stopped acknowledging is retried once per interval, not once per command.
`--diagnostic`'s "Fleet Health" section lists the commands in flight at the
last report. **Proven end to end by** `hermetic-journal`, which asserts
through the stub broker's twin that the 45 s `hold` command is named in
`commands.in_flight[0]`, that its `elapsed_seconds` reaches 10 while it runs,
and that the list is empty once nothing is running; and by
`hermetic-fleet-health` (sc-131253), which runs a command that writes 2 MiB
past a 1 MiB output ceiling and then one last line, asserts the heartbeat's
`last_output_line` is that line and its `stdout_bytes` at least 2 MiB while
the command still runs, then restarts the service under it and asserts the
twin's in-flight list is empty - the phantom-entry case sc-130762 fixed.

### Connecting Through an Outbound Proxy

The agent connected to IoT Hub with MQTT over TLS on 8883 and fell back to a
WebSocket on 443, which covers a network that blocks 8883 but allows 443
directly. It did not cover the common corporate network where every outbound
connection must go through an HTTP proxy: nothing the agent dialled consulted
a proxy, and a system service rarely inherits a user's proxy environment
anyway, so such an endpoint never connected and `--diagnostic` could not say
why. The WebSocket fallback itself was registered as a bare `wss://<hub>`, a
path IoT Hub does not serve; it now uses IoT Hub's `/$iothub/websocket`.

Since sc-129691 every outbound connection - the MQTT WebSocket transport, the
result postbacks, the install-time config fetch and the auto-update release
and download requests - resolves its proxy the same way:

1. **`proxy_url`** in the config file (`--proxy-url` at install or
   `--update`, where a blank value removes it, or the device twin's
   `proxy_url` while the agent runs, sc-132991, which is checked against the
   broker and tried before it is saved so it cannot cut the agent off,
   sc-151162 - see "Runtime Settings from the Device Twin"), an `http://` or `https://`
   URL with optional credentials. It applies to every destination, loopback
   included, except those `NO_PROXY` names, read with Go's semantics:
   `example.com` matches the name and its subdomains, `.example.com` and
   `*.example.com` subdomains only, and IP addresses, CIDR ranges, a port
   suffix and `*` work as usual.
2. Otherwise **`HTTPS_PROXY` / `HTTP_PROXY` / `NO_PROXY`** from the service's
   environment, with Go's standard rules (loopback is never proxied).

When a proxy applies to the hub, the agent tries the WebSocket through it
first, because MQTT over TLS on 8883 cannot traverse an HTTP proxy, and keeps
direct 8883 as the fallback; without one the order is unchanged. The wait for
the broker's answer covers every broker in that order, so a first broker that
hangs - a proxy that stalls the tunnel, a firewall that drops 8883 silently -
no longer uses up the whole wait before the fallback is tried. The WebSocket
is dialled through the agent's own CONNECT tunnel rather than the WebSocket
library's proxy dialer, which handles only `http://` proxies and panics on a
proxy status line without a reason phrase; the tunnel handles both schemes and
reports any refusal as an error. Each
connection logs which transport and proxy it used (`Connected to the broker:
transport="MQTT over WebSocket (443)" proxy=http://user:xxxxx@proxy:3128`).
Proxy credentials are redacted in every log line - including install's
"Received configuration" line - and in `--diagnostic`: a password is masked
and the user name kept, and a user name with no password is masked too, since
a proxy that takes a token as the user name carries the credential there. The
config file keeps them, under the owner-only permissions it already has. An invalid `proxy_url`
fails the install or `--update` that sets it; one found in an existing config
file is logged as an Error and ignored, rather than failing every connection.

The certificate of an `https://` proxy is checked against the host's system
trust store alone, for every connection: `mqtt_ca_pem` and `postback_ca_pem`
vouch for the server behind the proxy, not for the proxy (sc-143993).

`--diagnostic`'s "MQTT/WebSocket Connectivity" section prints the proxy in
effect and where it came from (`proxy_url`, or the environment of the shell
running the diagnostic, which may differ from the service's), tests direct
8883, direct 443 and 443 through the proxy separately - the last through the
same tunnel code the agent uses - and names the transport the agent would use,
read from the agent's own broker order. The diagnostic bundle masks the proxy
credentials the same way (see "Collecting a support bundle").

The same menu option then checks the engine (sc-132998). The hub check alone
passed an endpoint whose firewall allows the hub but blocks `*.rewst.io`:
commands arrive and run, and every result spools - the exact case a
technician runs the diagnostic for. The "Engine Connectivity" section
resolves the proxy the way the postback client does, tests a TLS handshake
to `rewst_engine_host` (port 443 unless the host names one) directly and
through the proxy, then sends an HTTPS `HEAD` to
`/webhooks/custom/action/diagnostic` along the path the agent would use, all
of them trusting `postback_ca_pem` as the postback does (sc-143993): any
HTTP answer, a 4xx included, proves the path is open through whatever
inspects it, and only a transport failure fails the check, with the error
and the usual tips. Beside the result it prints the postback spool: empty,
or how many results are waiting and for how long, so "engine unreachable"
and "results piling up" are read together. The section is captured into the
bundle's `diagnostic.txt` like the others.

**Proven end to end by** `hermetic-proxy`: the stub broker refuses direct MQTT
on 8883 - at the broker, since Windows Firewall does not filter loopback - so
the only way in is its WebSocket endpoint through the fixture's authenticated
HTTP proxy. The agent is installed with `--proxy-url
http://agent:s3cret-proxy@127.0.0.1:3128`; the job asserts it subscribes over
the WebSocket through the proxy, that the proxy carried the config fetch, the
MQTT tunnel and the result postback, that the password never reaches the log,
and that `--diagnostic` names the proxy and the transport that worked, and
reaches the stand-in engine through the proxy (its `HEAD` answered 405, with
no postback recorded). Since sc-151162 the same job then sets `proxy_url`
through the twin to the proxy with a wrong password and asserts it is
`rejected` with the proxy's 407 in `detail`. It then has the stub broker
refuse the device's new connections while keeping its current one
(`/_control/devices/{id}/offline?keep=true`), and sets `proxy_url` to the
same proxy spelled `localhost`, which passes the check. The job asserts the
trial is logged, the revert after 5 minutes names both proxies, and once
the broker lets the device back the acknowledgement is `reverted`, the
config file still holds the installed proxy, and the wrong password never
reached the log.

### Runtime Settings from the Device Twin

Every operational setting used to live only in the config file written at
install, so changing one meant re-running the installer or `--update` on the
endpoint: Rewst could not turn a fleet's logging to debug for an incident,
raise one customer's command timeout, or pause auto-updates for a change
freeze without touching every machine. Since sc-129688 the agent also takes
these settings from the device twin's **desired properties**. With your own
MQTT broker there is no twin: the same settings, with the same validation and
effects, come from a retained document on `mqtt_desired_topic` (sc-143995),
and what differs is described in "Runtime settings over the broker".

| Desired property | Validated like | Takes effect |
|---|---|---|
| `logging_level` | `--logging-level` (`info`, `warn`, `error`, `debug`, `off`) | at once |
| `command_timeout_seconds` | `--command-timeout-seconds` (positive integer) | from the next command |
| `max_output_bytes` | `--max-output-bytes` (positive integer) | from the next command |
| `postback_max_attempts` | `--postback-max-attempts` (positive integer) | from the next postback |
| `postback_base_retry_backoff_seconds` | `--postback-base-retry-backoff-seconds` (positive integer) | from the next postback |
| `worker_count` | `--worker-count` (positive integer, at most 256) | at the next safe point (below) |
| `disable_auto_updates` | `--no-auto-updates` (`true`/`false`) | at once: the auto-updater stops or starts |
| `release_channel` | `--release-channel` (`stable`, `beta`) | from the next update check; ends a wait for the update window |
| `update_window` | `--update-window` (`HH:MM-HH:MM`, or `""` for any time) | at once: an updater waiting for the window checks again under the new one (sc-132993) |
| `log_compress` | `--log-compress` (`true`/`false`) | at once: rotated copies are gzipped from now on, and turning it on compresses the plain ones there (sc-132996) |
| `health_report_interval_seconds` | `--health-report-interval-seconds` (positive integer) | at once: the running reporter re-arms its health ticker from now (sc-132991) |
| `command_heartbeat_seconds` | `--command-heartbeat-seconds` (positive integer) | at once: the running reporter re-arms its heartbeat ticker from now (sc-132991) |
| `log_max_bytes` | `--log-max-bytes` (positive integer) | from the next write: an active file already past a lowered ceiling rotates at the next line (sc-132991) |
| `log_max_files` | `--log-max-files` (positive integer) | at the next rotation, which discards the copies past a lowered count, plain and gzipped (sc-132991) |
| `syslog` | `--syslog` (`true`/`false`) | at once: lines also go to the system log (Windows Event Log, `logger` on Linux and macOS) or stop going there; the log file keeps every line either way (sc-132991) |
| `proxy_url` | `--proxy-url` (`http`/`https` with a host, or `""` for the environment's `HTTPS_PROXY`/`HTTP_PROXY`) | postbacks and the updater from their next request; MQTT at the next safe point (below) (sc-132991). A change to how the agent reaches its broker is checked first and saved only once a connection subscribes through it, or reverted after 5 minutes (below, sc-151162) |

On every connection the agent subscribes to
`$iothub/twin/PATCH/properties/desired/#` and the twin response topic
`$iothub/twin/res/#`, then asks for the whole twin (`$iothub/twin/GET`), so a
change made while it was offline is applied when it reconnects; after that
each PATCH applies as it arrives. A PATCH whose `$version` is not newer
than the one already applied is ignored, and a GET answer is ignored only
when it is strictly older, so a GET answer racing a PATCH cannot roll a
setting back while a GET at the applied version still fills in anything
missed. If the agent falls behind and has to drop twin messages, it reads the
whole twin again once any outstanding GET is answered. The worker count is
capped at 256 from every source - the CLI flag and the twin reject more, and
a config file carrying more is clamped - because each worker is started
before the agent connects, and an absurd value would otherwise fail every
start before the twin could correct it. A running command is never killed to apply a
setting: a new timeout or output ceiling applies from the next command, and a
new `worker_count` or `proxy_url` ends the connection cycle the way a SAS
renewal does - the next cycle starts its pool at the new size and connects
through the proxy now in effect (WebSocket first when a proxy applies to the
hub, as at install) while the old one finishes what it is running. A
`proxy_url` is acknowledged, and logged, with its password masked
(`http://agent:xxxxx@proxy:3128`, as `utils.RedactURL` renders it everywhere
else); the config file keeps it as given, as the installer writes it. A
value that fails validation is `rejected` and the proxy in effect is kept.

Validation proves only that a `proxy_url` is well formed. A proxy that is
down, on the wrong port or refusing the agent's credentials used to be
applied and saved all the same, and then blocked the very connection a fix
would have had to arrive over, until someone ran `--update --proxy-url` or
edited `config.json` on the machine. So since sc-151162 a `proxy_url` that
changes how the agent reaches its broker - which brokers it tries and through
which proxy, with `NO_PROXY` applied - is checked and tried before it is
saved:

- **Checked before it is applied.** While the current connection stays up,
  the agent opens the connection its next one would open, through the new
  proxy: each broker in order, with the same tunnel, TLS and WebSocket
  upgrade, closed before any MQTT packet is sent, each within the MQTT
  connect timeout (`mqtt_connect_timeout_seconds`, 30 s by default). If no
  broker can be reached, the setting is `rejected` and nothing changes. The
  `detail` gives the reason, for example `the broker could not be reached
  through it, so it was not applied: MQTT over WebSocket (443): the proxy
  http://agent:xxxxx@proxy:3128 refused CONNECT hub:443 with status 407; ...`.
  The setting is checked again on the next reconnect, or when the document
  is next delivered. A broker that answers the WebSocket upgrade with an HTTP
  error still counts as reached, because the proxy carried the connection to
  it.
- **Then tried for 5 minutes.** A proxy that passes the check takes effect at
  once for the next connection, the postbacks and the updater. It is
  acknowledged `applied`, with a `detail` starting `on trial:`. The config
  file keeps the previous proxy until a connection subscribes to the command
  topic through the new one; then the file is rewritten and `Kept proxy_url`
  is logged. A restart during the trial comes back on the previous proxy,
  because the file still holds it, so a reboot cannot make a bad proxy
  permanent. After the restart the twin's GET checks and tries the new proxy
  again.
- **Reverted if no connection subscribes in time.** After 5 minutes without
  one, the agent goes back to the previous proxy before its next connection
  (a reconnect wait that would run past the 5 minutes is cut short)
  and logs one Error naming both, passwords masked: `Reverted proxy_url: no
  connection subscribed through it within the trial; outbound connections go
  back to the previous proxy: proxy=... restored=...`. It records that URL in
  `proxy_reverted.json` beside the config file, as its SHA-256 and masked
  form, never the password. A document that still names that URL is
  acknowledged `reverted`, with the proxy in effect as `value` and when and
  why in `detail`, and is not tried again, even after a restart and even
  when another key's change raised the `$version`. To try the same URL
  again, remove `proxy_url` from the desired properties and set it again, or
  set a different one. A whole desired document that no longer names it (the
  twin's GET, a generic broker's document) also clears the record.

A change that leaves every broker's route as it was cannot cut the agent off,
so it is applied and saved at once, with no check and no trial. That covers
a generic broker on `tls://`, which never goes through a proxy, and a hub
that `NO_PROXY` exempts. The route is compared with the proxy the config
file holds, so during a trial a second change is checked against the proxy
last proven, not the one on trial: going back to the saved proxy ends the
trial with no check, and any other change is checked and tried, still
reverting to the saved proxy. The postbacks and the updater still use the new
proxy from their next request. An applied setting is written into the config file through
`utils.WriteFileAtomic`, every other key left as it was, so a restart keeps
it; with no desired property set the config file stays the source of truth.
A failed write is a Warn and the setting still applies to the running
process. The auto-update helper is started with the logging level, the
auto-update toggle and `syslog` in effect, so an update does not undo them.

Each key is acknowledged under `reported.settings_ack.<key>`, with every
field always present - IoT Hub merges reported properties recursively, so a
field left out would keep the previous acknowledgement's value. An
acknowledgement is published under its own request id and sent again, with a
doubling delay capped at ten minutes, until the hub answers it with a 2xx;
the GET on every reconnect re-acknowledges every key as well:

```json
"settings_ack": {
  "command_timeout_seconds": { "value": 300, "status": "applied", "desired_version": 7 },
  "worker_count": { "value": 10, "status": "rejected", "desired_version": 7,
                    "detail": "invalid worker-count: must be a positive integer" },
  "maxoutput": { "status": "unsupported", "desired_version": 7, "detail": "not a runtime setting; ignored" }
}
```

`applied` carries the value now in effect; `rejected` means the value failed
validation and `value` is the one kept; `unsupported` means the key is not on
the allow-list above and was ignored (at most 32 such keys are echoed per
document); `cleared` means the desired property was removed - the value in
effect is kept, so set a key explicitly to change it again; `reverted`
(`proxy_url` only, sc-151162) means the agent went back from that proxy after
no connection subscribed through it, and does not try it again until the
desired value changes - `value` is the proxy in effect. `desired_version`
is the desired properties' `$version` the acknowledgement answers, which is
how Rewst tells applied from pending: a key whose acknowledgement carries an
older version than the twin's desired `$version` has not been read yet.
Credentials, the hub and engine endpoints and every other config key cannot
be changed this way. The twin subscription is best effort: if it fails the agent logs a Warn
and runs on its config file, and the command path is never affected. Since
the agent now listens on the twin response topic it also logs a Warn when the
hub refuses a fleet-health update (a throttled or oversized PATCH), once per
streak of refusals; an answer to a request no longer awaited is only logged
at Debug. Turning auto-updates off while an update waits for running
commands lifts the hold on new commands at once, and is logged as the
updater stopping, not as an update failure.

**Proven end to end by** `hermetic-runtime-settings`: through the stub
broker's `/_control/devices/{id}/desired` control it sets
`command_timeout_seconds` to 3 on an agent installed with 120 and asserts a
45 s command is killed by the new bound, sets `logging_level` to `debug` with
an invalid `worker_count` and an unknown key and asserts the
acknowledgements (`applied`, `rejected`, `unsupported`) and debug lines in
the log without a restart, then restarts the service and asserts the config
file carries the timeout and the logging level while the rejected worker
count was never written. Since sc-132991 it also installs the agent with a
one-hour `--health-report-interval-seconds`, sets the twin's to 2 and asserts
a quick command's `completed_total` reaches the twin within 20 s (the
installed hour could not publish it), then sets `proxy_url` to the stub
broker's proxy on an agent installed without one and asserts the masked
acknowledgement, the next connection over WebSocket through the proxy (the
log line and the proxy's own tunnel count), a postback tunnelled through it
without a restart, no password in the log, and the config file keeping the
URL across the restart. Since sc-139470 the health interval's change also
turns `syslog` on: the acknowledgement must read `applied` and the quick
command's "Command completed" must reach the system log (journald, the macOS
unified log, the Application event log) on every platform.

### Verified, Version-Gated Auto-Updates

Every auto-update downloads a full agent binary and executes it as the
installer, so two questions have to be answered before that binary is trusted:
is it actually the release the agent asked for, and is it actually newer than
what is already running? Neither was checked before.

- **Checksum verification.** `Download` hashes the installer as it streams to
  disk and aborts — removing the temp file it already cleans up on any other
  download failure — unless the hash matches the SHA-256 digest GitHub's
  Releases API returns natively for that asset (`Asset.Digest`, format
  `sha256:<hex>`): GitHub computes this itself, server-side, from the bytes it
  received when the release was published, so there is nothing our own release
  job has to compute or upload alongside the binary. A missing digest, one
  using an algorithm other than sha256, or one that isn't a well-formed
  64-character hex string fails the same way: verification is required, not
  best-effort, so a corrupted-but-200-OK download, a tampered release asset, or
  a broken release job can never be executed. (An earlier version of this
  mechanism instead published a hand-computed `<binary-name>.sha256` sidecar
  asset per binary — `.github/workflows/sign.yml` still emits it for now as a
  safety net for agents built before this change, which keep expecting it on
  every future release until they themselves update, but nothing in the
  current agent reads it.)
- **Newer-than, not not-equal.** `Run` used to update whenever the latest tag
  differed from the running version at all. That also updates on an *older*
  tag — a release process mistake that republishes or points the check
  endpoint at a stale release would silently downgrade the whole fleet. The
  comparison is now a proper semantic version check (`isNewerVersion`): an
  update proceeds only when the latest release is semantically newer than the
  running version under full semantic-versioning precedence (the numeric
  components, then a full release above its pre-releases, then the
  pre-release identifiers; see "Release channels" below), and a tag that fails
  to parse — including a pre-release identifier with a leading zero or a
  character outside the grammar — aborts the check with an error instead of
  being guessed at in either direction.
- **A size ceiling on the download.** `Download` bounds the installer to 200 MiB
  regardless of the `Content-Length` header (which can be absent or wrong) —
  generous headroom over the compiled binary's actual size, so a legitimate
  release is never at risk, while a misbehaving or compromised release endpoint
  cannot fill the updates directory, and the volume under it, by serving an
  oversized or endless body. `downloadTimeout` already bounds how long the
  request runs; this bounds how many bytes it can deliver in that time.

#### Release channels

Until sc-129692 every agent followed one endpoint, `releases/latest`, so a
release reached the whole fleet within a check interval of being published
and there was no way to let a fix soak on a small ring first, or to deliver a
pre-release to anyone at all (GitHub excludes pre-releases from `latest`).
The `release_channel` setting selects the ring:

| Channel | The updater asks | Takes |
|---|---|---|
| `stable` (default) | `.../releases/latest` | the newest full release, never a pre-release |
| `beta` | `.../releases?per_page=30` (`agent.ReleasesListUrl`) | the highest version in the list, pre-releases included, drafts skipped |

It is set at install and on `--update` with `--release-channel`, saved in
the config file, changeable live through the device twin
(`release_channel`, applied from the next check because the updater reads
the live device), logged on every check (`Checking for updates:
channel=beta`) and reported beside the version in the twin
(`reported.release_channel`). The comparison that gates the update
(`isNewerVersion`) follows semantic-versioning precedence in full: a
pre-release of the next version is newer than the running full release
(`v1.6.1` → `v1.7.0-beta.1`), the full release is newer than every one of
its pre-releases (`v1.7.0-beta.2` → `v1.7.0`, so a beta device lands on
the same build as the fleet once it ships), pre-releases order by their
identifiers (`beta.1` → `beta.2`, numerically), and nothing ever moves
backwards. The same digest verification and size ceiling apply on both
channels, and the release endpoint's body is bounded (4 MiB) like the
config fetch and the download. A beta channel the check ran on is passed
to the `--update` helper (`--release-channel beta`), so it survives the
restart even when the twin's write of it to the config file failed; stable
is never passed, since it is the default the saved file already carries and
the helper is the downloaded binary, which may predate the flag (the live
smoke updates an integration build to the latest published release and
proved exactly that). `health.json` is
rewritten when it changes so a support bundle never contradicts its own
`config.json`. A saved `release_channel` that is neither name is reported
once at start and followed as `stable`. Because a beta orders above every
stable release of the same line, a ring on `v1.8.0-beta.0` does **not** take
a `v1.7.1` hotfix shipped meanwhile: cut `v1.8.0-beta.1` from `main` (which
now contains the hotfix) to carry it to the ring. The bare-number forms —
the `x-rewst-agent-smith-version` header and the `AGENT_SMITH_VERSION`
variable (`version.Number`) — report the numeric prefix (`1.8.0` on
`v1.8.0-beta.0`), since they have only ever carried `MAJOR.MINOR.PATCH` and
a consumer that splits them into integers must not break on the beta ring;
the twin's `agent_version` and the startup log keep the full tag.

**Publishing.** The release workflow (`.github/workflows/release.yml`) takes
a `channel` input: `stable` is today's bump-and-release from `main`;
`beta` runs commitizen's pre-release bump (`cz bump --prerelease beta`,
`vX.Y.Z-beta.N` under the `semver2` scheme in `.cz.toml`, which renders
full releases exactly as before), may run from a branch, and publishes a
GitHub **pre-release**, which `releases/latest` keeps ignoring. The beta
leg refuses a branch that does not contain `main`'s latest stable release,
because a beta is numbered from the highest tag reachable from the branch
and one cut below the published stable would never be installed; the
build and release jobs check out the tag the bump pushed rather than the
branch head. `changelog_merge_prerelease` folds the betas' commits into the
stable release's notes, and the Windows build stamps winres with the
numeric prefix (winres takes four numbers, not `1.8.0-beta.0.0`). The
rollout practice: the Rewst IT org's agents run on `beta`, so a fix is
proven there before the fleet takes the full release; customers who need
stability stay on `stable` by default.

**Proven end to end by** `TestReleaseChannels` in `test/e2e` (the `e2e-go`
gate): against the in-process release stub publishing `v0.0.0-it` as the
latest full release and `v99.0.0-beta.1` as a pre-release, the integration
build on `--release-channel beta` reads the list and decides to update to
the pre-release, and on `stable` reports "No updates available"; the
channel is saved in the config file and logged on each check.

### Retrying the Config Fetch

The install-time `POST` to `--config-url` is answered by a Rewst workflow behind the engine's front door, and a fraction of requests come back with the engine's own ceiling (`408`), a gateway error (`5xx`), a rate limit (`429`) or a transient routing `404` whose body says `Workflow was not found`; a fresh attempt a few seconds later succeeds. Config mode now classifies the answer: those, and a request that never completed (connection refused, DNS, the request timeout), are **transient** and retried on a jittered exponential backoff (`utils.JitteredBackoff`) starting at 5 seconds and capped at 30, three attempts in total; any other non-2xx is a **refusal** (wrong trigger URL, wrong secret, bad payload) and fails immediately with the status and a body excerpt in the error. Each retry is an `Info` line naming the attempt and the reason, and an exhausted transient says so: `failed to fetch configuration: status 408 (transient; gave up after 3 attempts)`. A `429` or `503` that names a `Retry-After` is waited for (sc-132997): the header's value, floored at the delay the schedule would have waited anyway and capped at the schedule's 30 s ceiling, in place of the jittered backoff for that attempt. Before sc-118306 the first transient answer failed the install outright, which in the integration suite was the largest single source of red runs and for a technician was an install that fails once and works on the second try. The budget is adjustable with `--config-max-attempts` and `--config-base-retry-backoff-seconds`.

**Proven end to end by** `TestInstall/FailsFastWhenTheConfigLacksADeviceID` in `test/e2e` (sc-126322): the in-process config endpoint answers 200 with a configuration that has no `device_id` - what the Rewst endpoint returns when its integration token has expired or the IoT Hub daily quota is exhausted - and the install must refuse it with `missing required field: device_id` after a single request, without a retry backoff, leaving no service registered and no files behind.

### Bounded Config-Fetch Response

The auto-update download is not the only response body the agent buffers in
memory. Config mode's install-time `POST` to `--config-url` reads the Rewst
config endpoint's reply the same way, and it gets the same treatment: the body
is read through an `io.LimitReader` bounded to **10 MiB**
(`maxConfigResponseSize`, `cmd/agent_smith/config_context.go`), and a response
that runs past the ceiling aborts the install with
`configuration response exceeds maximum allowed size of <n> bytes` rather than
parsing the prefix that arrived.

The ceiling is deliberately enormous relative to what a legitimate reply looks
like — a single small JSON object holding a device id, two hostnames, a key and
a handful of tuning fields, on the order of a kilobyte — so no real
configuration is ever at risk, while still sitting far below a size that could
put memory pressure on the machine being installed. `configHTTPTimeout` (5
minutes) already bounds how long the request may run, but a slow-but-steady
sender can still deliver an effectively unbounded body inside that window, so a
compromised, misconfigured or DNS-hijacked config endpoint — or a proxy or
middlebox on the path to it — could otherwise drive unbounded allocation on the
client during install. Unlike the auto-update path this runs once, at install
time, rather than repeating on a schedule; the bound costs nothing either way.

Rejection happens before the body is unmarshalled, so a truncated payload can
never be partially applied: the install fails with the size error and the
existing installation, if any, is left untouched.

### Updating Only Between Commands

An update stops the service, replaces the binary and starts it again. Until
sc-119836 nothing checked whether a command was executing at that moment: the
stop cancelled the workers, which killed the running command's process tree,
and the next start reported it to the engine as `interrupted` — a half-applied
installer whose cause was the agent upgrading itself. Since sc-118039 that was
the **only** remaining path on which the agent killed a running command for a
reason unrelated to the command, and a release is followed fleet-wide by a wave
of update checks, so the overlap concentrated in the hour after each Agent Smith
release.

The updater now consults the service (`agent.CommandActivity`, implemented by
the service context's in-flight counter) after the download and before it
launches the `--update` helper:

- If a command is executing, it logs `Deferring update until in-flight commands
  finish` at Info with the count and re-checks every 30 seconds. The download
  is kept, so however long the wait, it is not repeated.
- While an update is pending the workers **park** every journaled command they
  dequeue instead of executing it (`Holding queued command for the pending
  update; it runs after the restart`). The entry stays pending and not started
  in the journal, so the restarted agent replays it exactly as if it had been
  queued when the old process died. This is the bound that keeps a steady stream
  of commands from deferring the update forever. A command the journal could
  not record cannot be parked without losing it, so it runs, and the wait covers
  it like any other.
- The wait is bounded by the per-command timeout plus one minute: every command
  either finishes or is killed by its own deadline inside the timeout, so only a
  command the deadline failed to end can exceed it. Past the bound the update
  proceeds and says so at Warn (`Proceeding with update although commands are
  still executing`), so a hung command cannot block a security release
  indefinitely; that command is reported as `interrupted`, as before.
- The hold outlives the launch by ten minutes, which the helper's stop needs
  only seconds of. If the helper never stops the process (it crashed before the
  stop), the hold lapses and the parked commands are replayed on the next
  connection cycle rather than being refused for the rest of the process's
  life. A helper that fails to start, or an updater stopped mid-wait, lifts the
  hold at once.

### Auto-Update Maintenance Window

An update restarts the agent's service whenever the check lands on a newer
release and no command is executing (see "Updating Only Between Commands"). On
an MSP's customer endpoints that is a restart during business hours, and the
only lever was `disable_auto_updates`, all or nothing and turned back on by
hand. Since sc-132993 an `update_window` limits when the restart may happen:

```json
"update_window": "22:00-04:00"
```

The window is `HH:MM-HH:MM` on a 24-hour clock in the endpoint's **local**
time, from the start up to but not including the end. It may cross midnight,
as above. Empty, the default, means any time. A window that starts and ends at
the same minute is refused rather than guessed at; leave it empty for any
time. It is set at install and on `--update` with `--update-window`, and
through the device twin as `update_window` (see "Runtime Settings from the
Device Twin"). A saved value that does not parse is reported once at service
start as an Error and ignored, so the agent updates at any time rather than
never.

The window gates the download and the restart, not the check. The check still
runs on its schedule, every 48 hours by default. When it finds a newer release
outside the window, the agent:

- logs `Update available; waiting for the update window` once at Info, with
  the version, the window and when it next opens;
- reports it in the twin's fleet health as `health.update`, with `available`,
  the pending `version`, the `window` and `window_opens_at` (see "Fleet Health
  in the Device Twin");
- waits until the window opens, at most a day, without downloading anything
  or holding any command. It re-reads the wall clock at least every 15
  minutes, so a clock step or a daylight-saving change moves the opening it
  waits for. A service stop ends the wait at once
  (`Update window wait abandoned: updater stopping`);
- ends the wait at once when the device twin changes `update_window` or
  `release_channel`, and checks again under the new settings;
- when the window opens, logs `Update window open; checking for the release
  again`, checks again so it installs what the channel points at by then, and
  proceeds as before: download and verify, then the in-flight command hold of
  "Updating Only Between Commands".

The 48-hour interval is why the updater waits instead of skipping to the next
check: a check every two days would rarely land inside a two-hour window.
Inside the window, or with no window, nothing changes.

**Proven end to end by** `TestUpdateWindow` in `test/e2e`, part of the
`e2e-go` merge gate on all three platforms. The integration build is updated
with a window that opens two to three minutes later, against a release stub
that publishes a newer full release. The test asserts the window is saved in
the config file and the first check logs the wait with the version and the
window. Until just before the window opens, the agent must not decide to
update. It must then decide to update, at a log timestamp no earlier than the
opening, after logging that the window opened. The window is minute-granular,
so the story's "a window that opens in 30 s" became the next whole minute that
leaves the restart and the 30-second first check room to land before it.

### Rolling back a failed update

The auto-updater verifies what it downloads (digest, size, version gate), and
the `--update` helper it starts stops the service, swaps the binary atomically
and starts it again. Until sc-132989 nothing checked that the new agent
worked. A release that started but crashed on its first connect, panicked on a
config field or never subscribed left every endpoint that took it offline
until a fix shipped and the fleet pulled it, and no copy of the previous
binary was kept to go back to.

The helper the auto-updater starts now does this:

1. **Keeps the binary it replaces.** Before it stops the service it copies the
   installed executable to `<data directory>/updates/previous/<version>`, under
   the version that binary was stamped with (read from the Go build
   information the release build records, `unknown` for a binary without the
   stamp), and removes any older copy, so the folder holds one agent binary.
   If the copy cannot be made, the update is aborted before anything is
   stopped.
2. **Records the update as pending** in `<data directory>/updates/last_update.json`
   (`from`, `to`, `at`, `outcome`) and starts the new release as before.
3. **Waits for the new agent to subscribe**, for up to
   `update_verify_seconds` (default 300; `--update-verify-seconds` at install
   or `--update`). The new agent confirms the record (`outcome: updated`) the
   first time it subscribes, before its first fleet-health report, and that is
   what the helper waits for. It polls the record and the service manager
   every second and stops waiting early when the service has stopped three
   times, or has stayed stopped for 30 seconds (the Windows SCM does not
   restart a crashed service, and systemd stops after its start limit).
4. **Rolls back when the wait fails**, or when the new release does not
   start at all. It stops the service, waits for the process to exit (the
   same bounded wait the update uses), writes `config.json` back as the
   update found it and then the kept binary, with the same atomic writes,
   records `outcome: rolled_back` with the reason, and starts the service.
   The configuration goes back too (since sc-141247) because the update saves
   its flags into it before it swaps the binary, and a saved flag - a
   `--proxy-url` that does not work, say - can be why the agent never
   subscribed; reinstalling only the binary would leave the endpoint offline
   and blame the release. It logs one Error naming both versions:
   `Update rolled back: the updated agent failed verification and the previous version was reinstalled: from=v1.11.0 to=v1.12.0 reason="it did not subscribe within 5m0s"`.
   If a step of the rollback itself fails, the record says `rollback_failed`
   with the step. If the previous configuration or binary could not be
   written back, the new release is started again rather than leaving no
   agent running.

The auto-updater then **skips the release it rolled back from**. When its
next check finds the same tag, it logs
`Skipping the release: an update to it was rolled back on this endpoint; waiting for a newer one`,
reports the release in `health.update` with `skipped: true`, and downloads
nothing. A newer release is installed as usual and replaces the record. A
record that cannot be read is a Warn and no skip, so a corrupt file cannot
strand an endpoint on its version.

The outcome is in the device twin as `health.last_update`
(`{"from", "to", "at", "outcome", "reason", "trigger"}`; see "Fleet Health in
the Device Twin") and in `--diagnostic`'s Fleet Health as `last update:
v1.11.0 -> v1.12.0 outcome=rolled_back trigger=auto at=... reason="..."`.

Limits:

- **A manual update is verified only with `--verify-update`.** The helper
  knows the auto-updater started it because it runs from the agent's own
  updates directory under the name the download gives it. Without the flag a
  run by hand is not verified: it may reinstall the version already running,
  and it is how an agent whose connection is broken for other reasons gets
  repaired (a new `--proxy-url`, say).
- **A device that cannot reach the hub at all rolls back too.** The helper
  cannot tell a release that cannot subscribe from a network that will not
  let any release subscribe. Such a device stays on its version and skips
  that release; the next newer release is tried again.
- **The release being installed must have this feature**, since the helper
  is the downloaded release. The skip is read by the agent rolled back to, so
  an agent older than this feature that is rolled back to downloads the same
  release again at its next check, and is rolled back again.
- **A helper that dies mid-wait leaves the record pending** (a reboot during
  the window, say). If the new release subscribes after the restart it
  confirms the record. If it does not, nothing rolls it back.

**Proven end to end by** `TestUpdateRollback` in `test/e2e`, part of the
`e2e-go` merge gate on all three platforms. The integration build runs with
auto-updates on and `--update-verify-seconds 20`, against a release stub that
serves the release build under the version it was stamped with. The
integration build downloads it, verifies the digest and starts it as the
helper. The helper keeps the integration build, installs itself and starts.
The release build cannot subscribe to this suite's unreachable hub, so when
the window ends the helper reinstalls the integration build. The test asserts
the Error line names both versions and the reason, the installed executable
and the kept copy are the integration build's bytes, the record says
`rolled_back`, and the integration build's next check logs the skip without
downloading the release again. The story sketched serving a release that
exits at once, but the helper is the downloaded binary itself, so a binary
that cannot run cannot install anything. A release that cannot subscribe fails
the same check. The unit tests cover a release that keeps stopping, one that
stays stopped, one that does not start, and every way a rollback can fail.

#### Verifying a manual update

An `--update` run by hand - by an operator, an RMM script or a Rewst
workflow - is not verified unless you ask: it returns as soon as the service
starts and exits `0` even when the updated agent never connects. Fleets with
auto-updates off (`--no-auto-updates`, `disable_auto_updates`) push releases
this way, often to many endpoints at once, and an agent that never subscribes
cannot receive the command that would fix it. Add `--verify-update` (sc-141247)
and the run does what the auto-updater's helper does: it keeps the installed
binary, records the update as pending (`"trigger": "manual"`), waits up to
`update_verify_seconds` for the new agent to subscribe - `--update-verify-seconds`
on the same command line sets it for this run and saves it - and, when it does
not, reinstalls the previous binary and `config.json` and starts it. The flag
itself is not saved.

The exit status says how it ended:

| Status | Meaning |
|--------|---------|
| `0` | The updated agent subscribed. |
| `1` | The update failed before anything changed (or the command line was refused); the installation is as it was. |
| `3` | The update was rolled back: the previous binary and `config.json` were reinstalled and started. The `Update rolled back` line gives the reason, usually that the agent did not subscribe within the window. |
| `4` | The rollback could not be completed; the log and `last_update.json` name the step. |

`2` is not used: it is the Go runtime's status for a crash, which must not
read as a clean rollback. Without `--verify-update` the run behaves as before
and exits `0`.

The opening lines say how long the run may take:
`Verifying this update: ... window=5m0s timeout_to_allow=10m0s`. On success the
wait is seconds; on failure it is the window plus the rollback. Give the
command at least the window plus five minutes - up to two for the old agent to
exit before the swap, up to two for the updated one to exit in a rollback, and
a margin. A timeout that kills the run between the rollback's stop and its
start leaves the endpoint with no agent running.

It is opt-in because the run waits, because some manual updates can never
subscribe (preparing a machine image offline, or installing a build to
troubleshoot a connection problem), and because every existing script would
otherwise see a new exit status and a longer run. A manual rollback skips the
release like an automatic one: an endpoint with auto-updates on does not
install that release again until a newer one ships.

**Proven end to end by** `TestUpdateRollback`'s `ManualVerifyUpdateRollsBack`
subtest: after the auto-update scenario it runs the release build by hand with
`--update --verify-update --update-verify-seconds 20 --logging-level debug`,
which cannot subscribe to the suite's unreachable hub either, and asserts the
exit status is `3`, the installed executable and `config.json` are
byte-identical to before the run, and the record says `rolled_back` with
`trigger: manual`. The unit tests also cover a verified manual update that
subscribes, a binary that cannot be written (`config.json` is put back and the
run exits `1`), a pending record that cannot be written, a service that cannot
be re-registered for `--service-username`, and a rollback whose configuration
or binary cannot be written back.


### Capped and Jittered Auto-Update Retries

When an update check or download fails, the agent retries on an exponential
schedule (base 5 minutes, doubling per retry, 5 retries) before waiting out the
next 48-hour check interval. Two bounds keep that schedule safe at fleet scale:

- **A cap.** No single retry sleep exceeds **1 hour**, or a quarter of the check
  interval when that is shorter (integration builds shorten the interval via
  ldflags). Without a ceiling the doubling reaches a 42-hour sleep by retry 10 —
  longer than the interval the retries are nested inside — and a large retry
  count overflows the doubling into a negative duration, which makes the wait
  return immediately and spin the retry loop against the release endpoint. The
  schedule is computed by iterated doubling with an early exit at the cap, so no
  intermediate value can overflow and every slot is strictly positive and
  bounded.
- **Jitter.** Each slot is spread by up to **±25%**, mirroring the reconnect and
  postback backoffs. An unjittered schedule makes every agent that failed at the
  same moment retry at the same instants, so a GitHub releases outage or rate
  limit turns the whole fleet into a synchronized retry storm that sustains the
  condition it is recovering from and keeps endpoints on older versions long
  after the outage ends. Jitter is applied after the cap, and a slot that would
  exceed the cap is reflected back under it rather than clamped to it — clamping
  would land half of every capped slot on exactly the ceiling, so a fleet held at
  the cap by a long outage would re-synchronize there.

The backoff wait stays interruptible by the service stop signal, so a stop is
never delayed by a pending retry, and a retry that succeeds resets the schedule
for the next cycle.

### Reclaiming Downloaded Installer Binaries

Every auto-update downloads a full agent binary and executes it as the installer.
That file has to survive the download — the installer is spawned detached and the
process that could delete it afterwards is the one the installer replaces — so
the agent cannot clean up after itself on the update path. Nothing else did
either, so one orphaned binary (tens of megabytes) accumulated per update for the
lifetime of the installation. On the space-constrained systems where that matters
most — thin VDI images, small VM system disks, appliances — a full temp volume is
not just an agent problem: it breaks Windows Installer, application logging, and
anything else that needs scratch space, and the agent's own next update fails
because it can no longer allocate a temp file.

Two changes reclaim the space:

- **Downloads land in a directory the agent owns.** Installers are written to
  `<data directory>/updates` (`C:\ProgramData\RewstRemoteAgent\<orgId>\updates`,
  `/etc/rewst_remote_agent/<orgId>/updates`,
  `/Library/Application Support/rewst_remote_agent/<orgId>/updates`) instead of
  the shared system temp directory, with the directory created `0700`. A full
  agent binary is no longer left executable and world-readable, the sweep below
  only ever runs against a directory this agent created, and endpoints that mount
  `/tmp` `noexec` — a common hardening baseline — can execute the installer at
  all. Uninstall already removes the data directory wholesale, so nothing is left
  behind.
- **A startup sweep removes what previous updates left.** On every service start,
  after the service has reported itself running, installer binaries older than
  **24 hours** are removed. Because a successful update restarts the agent, each
  start reclaims the previous update's installer and leaves the current one
  alone, so steady-state usage is a single file rather than one per update. The
  legacy shared temp directory is swept as well, so an upgraded endpoint reclaims
  everything it has accumulated since it was installed rather than only stopping
  the growth from here on.

The sweep is deliberately conservative, matching the existing stale-script sweep:
only regular files (never symlinks or device nodes) whose name is exactly the
`installer-<digits>.bin` pattern `os.CreateTemp` produces, and only those past the
age threshold — which is why it is safe to point at a directory shared with the
rest of the system. The pattern is a shared constant used by both the download
and the sweep, so the two cannot drift. It is best effort throughout: an
unreadable directory or an unremovable file (a Windows installer still running
holds its own image open) is logged and skipped, never failing or delaying agent
startup. A non-zero number of removals is logged at `Info` with the count and
directory; individual removals are logged at `Debug`.

### Notification Plugin Supervision

Notification plugins run as separate subprocesses reached over RPC, and every
notification the agent sends is best effort — a delivery failure never interferes
with command execution. On its own that combination hides a plugin that dies:
once the subprocess exits, its RPC client stays broken forever and every later
notification (`AgentStatus:Online`/`Offline`/`Reconnecting`, `AgentPostbackFailed`,
`AgentMessageDropped`) silently goes nowhere.

Loaded plugins are therefore supervised for the lifetime of the service:

- A subprocess that exits or crashes is detected — by a health check that polls
  every 30s, and immediately on the notification path if one arrives first — and
  **relaunched**, so notifications resume without restarting the agent.
- Relaunches use an exponential backoff (5s up to 5 minutes) so a plugin that
  crashes on startup cannot turn into a process-spawn loop. A plugin that ran
  for at least 2 minutes before dying is treated as a one-off and relaunched
  immediately.
- Failures are observable instead of silent: a failed delivery is logged at
  `Error` level once per failure transition (with a matching recovery line), so a
  persistently broken plugin cannot flood the log, and cumulative counters for
  missed notifications, restarts and failed restarts are reported in a
  `Plugin notification health summary` line on shutdown.
- An error the plugin itself returns is counted and logged but leaves the healthy
  subprocess running; only a broken RPC channel triggers a relaunch.

Deployments with no plugins configured are unaffected — no supervision runs.

### Bounded Notification Plugin RPC Calls

The health check above only detects a subprocess that has actually **exited** —
it reads an in-process exit flag and performs no RPC. A plugin whose process is
still alive but has deadlocked internally (blocked on a channel that's never
signaled, stuck on a downstream call) is invisible to it, and the `Notify` RPC
call itself used to have no deadline: `net/rpc`'s `Call` blocks until a response
arrives, however long that takes. Since every message and status transition
calls `Notify` on every loaded plugin, one plugin hanging without crashing could
silently exhaust the whole worker pool over time — command execution stalling
fleet-wide with MQTT connectivity still looking perfectly healthy, and no error
anywhere pointing at the cause.

Every `Notify` call is now bounded by a **10 second** timeout, matching the
deadline pattern already used for MQTT operations:

- A call that does not return within the timeout is abandoned and treated as a
  plugin failure — counted and logged once per failure transition, exactly like
  a crash — rather than blocking the calling worker any longer.
- The failure is tracked in its own counter, separate from other notify
  failures, so a hang is observable as distinct from a crash or a plugin-
  returned error in both the logs and the `Plugin notification health summary`.
- Because the subprocess is still alive at this point, dropping the handle also
  **kills it** (the same teardown `Kill` uses), so the next `Notify` or health
  check relaunches a fresh subprocess on the existing backoff schedule instead
  of repeatedly timing out against a permanently wedged process.

The timeout is a fixed constant rather than a device config knob: unlike the
MQTT timeouts, it bounds RPC to a subprocess the host itself launched on the
same machine, not a network endpoint an operator might need to tune.

## Build
Required tools and packages:

- [Go](https://go.dev/dl/) 1.27.5, the version `go.mod`'s `go` line names. CI installs that version from `go.mod` (`actions/setup-go`'s `go-version-file`), so `go.mod` is the one place to change it.

- [commitizen](https://commitizen-tools.github.io/commitizen/): To use a standardized description of commits. CI installs the version `.github/ci/requirements.txt` pins; install the same one:
  ```
  pip install -r .github/ci/requirements.txt
  ```

- [go-winres](https://github.com/tc-hib/go-winres): To embed icons and file versions to windows executables. Nothing to install: `go.mod`'s `tool` block pins it, and `scripts/build.ps1` runs it as `go tool go-winres`.

Run the following command using `powershell` or `pwsh` to build the binary:
```
./scripts/build.ps1
```

## Testing and Coverage

Agent Smith maintains high code quality through comprehensive testing with an **80% coverage threshold**.

### Running Tests

**Run all tests:**
```bash
go test ./...
```

**Run tests with verbose output:**
```bash
go test ./... -v
```

**Run tests for a specific package:**
```bash
go test ./cmd/agent_smith -v
go test ./internal/service -v
go test ./plugins -v
```

**Run a specific test:**
```bash
go test ./cmd/agent_smith -v -run TestLoadConfig
```

### Coverage Reports

**Generate coverage report:**
```bash
./scripts/coverage.ps1
```

This script:
- Runs tests across all packages
- Generates coverage profiles
- **Enforces 80% minimum coverage threshold**

> **Note:** When running tests locally on Linux, some tests write to `/tmp/rewst_remote_agent/scripts`. If that directory was created by `root` (e.g., via `sudo`), your user won't have write access. Fix it by running:
> ```bash
> sudo chmod -R o+w /tmp/rewst_remote_agent
> ```

### Test Categories

**Unit Tests**: Test individual functions and components in isolation
- Message parsing and validation
- Configuration loading
- SAS token generation
- Path resolution

**Integration Tests**: Test component interactions
- MQTT message flow (with test broker)
- Service lifecycle (start/stop/restart)
- Plugin loading and notifications
- Command execution and postback

The suite's `send-command` action (`.github/actions/send-command/send-command.sh`) classifies every answer from the Rewst engine so a red step names its cause: `request-failed` (curl itself), `engine-timeout` (the engine's own ceiling), `engine-transient` (a 5xx, or the transient 404 "Workflow was not found"), `engine-refusal` (any other 4xx), `command-timed-out` (this command's postback, but the device killed it at its per-command timeout before it printed the expected output - a slow runner against a short timeout, sc-138191), `wrong-result` (a 2xx that is not this command's postback, usually another agent on the same device id) and `success`. Timeouts and transients retry on a bounded schedule with a warning per attempt; refusals, timed-out commands, wrong results and curl failures fail on the first attempt. Steps whose output is fixed pass `expected_output` so a foreign result fails at the send rather than at the log assertion after it. The action also reports how many attempts it made (`attempts`) and how the last was classified (`class`): a retried send may have run the command twice, because both the engine-timeout and the transient 404 have been observed *after* the engine dispatched (run 37633504250 answered 404 "Workflow was not found" and the device then executed the command twice, two seconds apart), so the bounded-output assertion takes `dispatches` from that output and accepts one truncation warning per copy rather than exactly one - what it has to catch is truncation logged per write, which would be hundreds. `test/sendcommand` runs the script against stub engines for every class under a plain `go test ./...`.

#### Race detector in CI

The `Test` workflow runs the unit suite twice on ubuntu and macOS: once plainly and once under `go test -race`, as a separate step so a data-race report is distinguishable from a test failure in the job summary. The agent's command path is concurrent in ways a plain run cannot check - a worker pool that outlives its connection cycle and overlaps the next, the journal ownership map, the postback spool flushed on one goroutine while workers write to it, the log rotator's drain-before-swap - and every one of those was verified under `-race` locally before it merged with nothing enforcing it (sc-119837). Windows is excluded because `-race` needs cgo and a C toolchain the hosted runner does not reliably provide; the Windows-only files are covered by the `GOOS=windows` vet and lint jobs. Run it locally with `go test -race ./...`.

`test/workflowlint` guards the workflow file itself under the same `go test ./...`: no matrix variable may be spliced into the agent's arguments (a Windows-only `--disable-agent-postback` used to ride along in one and was inherited by seven unrelated update steps, so five scenarios silently ran with the agent postback disabled on Windows alone - sc-117885), and `--disable-agent-postback` may appear in exactly one, Windows-only, step: the one that verifies it.
#### Deterministic unit tests

A unit test may not synchronise with a goroutine, or assert that nothing happened, by sleeping a guessed number of milliseconds: that passes on the laptop it was written on and fails on a starved runner with no change to the code under test. Tests wait for the observable they care about (a counter, a channel the fake closes when it is reached, a log line) with a bounded poll, or drive an injected clock (`postbackSpool.now`), and the only elapsed-time assertions left are generous upper bounds that fail on a hang, never on a slow runner. `test/sleeplint` fails the build for any `time.Sleep` in a `*_test.go` without a `// sleep-ok:` justification on the same or preceding line; the justifications in the tree are poll intervals inside bounded loops, deliberately aged artefacts, and a helper-process body (sc-119840).

#### Hermetic command-path job

`test-hermetic` runs the command path end to end with no dependency on Rewst or Azure (sc-117887). The `test/stubbroker` fixture is now both the device's broker and its engine: the broker tracks, per device, a queue of cloud-to-device messages and the ones in flight at QoS 1, delivers the queue when the device subscribes, retires a message on PUBACK, and puts unacknowledged messages back on the queue when the connection drops so the next subscriber receives them again with the DUP flag - the IoT Hub behaviour the command journal is built against. The stand-in engine serves the suite's trigger (`/webhooks/custom/trigger/...`, multipart `device_id` + `commands`, blocking for the device's postback and answering in Rewst's envelope or with its 408 timeout body), the agent's postback receiver (`/webhooks/custom/action/{post_id}`, first report 200, duplicates 400 "fulfilled") over TLS with the same CA the broker installs into the host store, and a control surface (`/_control/enqueue`, `/_control/postbacks`, `/_control/devices/{id}`) so the harness can owe a device work without waiting and read what came back. The stub config endpoint serves a per-run `device_id` pointing at the fixture. The job installs the agent with `--worker-count 1`, round-trips a success and a failing command through the stand-in engine, then queues five slow commands, kills the agent with one executing and four queued, and asserts from the engine's side that all five are reported exactly once with exactly one `interrupted` - the sc-115628 QA step the live suite could never automate. The two PowerShell scripts that drive that scenario (`.github/workflows/it-scripts/hermetic-*.ps1`) run under the plain `go test ./...` in `test/hermeticscripts` against a stub of the fixture's control surface, because the first full run failed on exactly the kind of fault only a run would otherwise reveal: `Invoke-RestMethod` returns a JSON array as one `Object[]` value, so the assertion's `@(...)` saw a single element and matched nothing, and the enqueue script sent a raw payload that bypassed the fixture's UTF-16LE/base64 encoding, so the agent rejected the plain text and posted back an error instead of running for 30 seconds. It ran with `continue-on-error` while it accumulated green runs; since sc-126320 it gates the merge with the other hermetic jobs (see "Which e2e jobs gate the merge" below).

#### Bounding the e2e jobs

The end-to-end workflow (`e2e.yml`, manual dispatch with an `os` input; concurrency group `e2e`) is split into scenario-scoped jobs that each start from a fresh install (sc-126317). The **live** jobs install from the Rewst config endpoint through the shared `e2e-setup` action and run **one after another**: the live config endpoint gives every install on a platform the same device id, so two live agents at once kick each other off IoT Hub and commands land on whichever holds the connection (the first parallel run proved it on every platform). Each live job is chained behind the previous one with `needs` and `if: !cancelled()`, so a failing scenario never skips the ones after it. The **hermetic** jobs (sc-126319) install from the stub config endpoint through `hermetic-setup` under a per-job device id (`hermetic-<run>-<os>-<job>`) and talk only to the stub broker and stand-in engine on the runner, so they run in parallel with everything, cost the IoT Hub nothing, and gate the merge from day one. The jobs: live: `live-lifecycle` (install, success/failure commands, logging level, syslog, uninstall), `live-auto-update` (the happy path against the real release endpoint), `live-wedged-broker` (SUBACK withheld: bounded subscribe, prompt stop, recovery), `live-service-user` (install and update as a dedicated service account) and the Windows-only `live-windows-only` job (the `--disable-agent-postback` check; skipped outright when windows-latest is not dispatched); hermetic: `hermetic-command-timeouts` (default and configured), `hermetic-output-bounds` (stdout/stderr floods), `hermetic-timeout-composition` (a flooding command that then hangs: bounded output and the timeout together), `hermetic-connection` (the broker drops the device and refuses it for 45 s through the fixture's `/_control/devices/{id}/offline` control, then readmits it; SAS renewal) and the Windows-only `hermetic-child-process` (the kill through the job object), `hermetic-postback-spool` (a result spooled on 5xx and delivered later; a rejected result passed over, then abandoned), `hermetic-postback-ca` (a results server behind a private CA: the result refused and spooled without `postback_ca_pem`, delivered with it, and `--diagnostic --json`'s engine checks either way, sc-143993), `hermetic-journal` (redelivery after a lost PUBACK acknowledged without execution; the journal full and recovered) and `hermetic-clock-step` (a queued command replayed across a 25 h forward step; a backward step reported once), all driven through the fixture's control surface (sc-126322), `hermetic-runtime-settings` (desired properties applied live, acknowledged and kept across a restart, sc-129688; `syslog` turned on and a command's completion found in the system log, sc-139470) and `hermetic-fleet-health` (heartbeat last line past the output ceiling, no phantom in-flight entry after a restart, the command counters, `--diagnostic`'s Fleet Health, sc-131253) and `hermetic-proxy` (only an authenticated HTTP proxy as egress: config fetch, MQTT over WebSocket and postbacks through it, credentials never logged, sc-129691; the redacted `--diagnostic --bundle`, sc-129690, and `--diagnostic --json`'s exit code and checks, sc-132994; and a runtime `proxy_url` refused when the broker cannot be reached through it, and one that never carries a connection to the subscription reverted after its 5-minute trial, sc-151162) and `hermetic-log-rotation` (a small log rotated by a burst of commands with `--log-compress`: every copy gzipped within the retention bound, and the bundle carrying them as plain text, sc-132996) and `hermetic-generic-broker` (a generic MQTT broker as the gateway: a command over its topic, a refused login logged without the password, sc-139471; the agent's state and presence retained on their default topics, with the last will when the connection is cut and `stopped` after a clean stop, sc-143992; runtime settings applied, rejected and cleared from the retained document and unchanged by a restart, sc-143995; `--diagnostic --json`'s `hub.broker_certificates` passing with the stub CA's expiry and the CA listed in the retained state's `health.certificates`, sc-143994) and `hermetic-results-topic` (results published to the generic broker's `mqtt_results_topic` instead of posted: one on the topic in its envelope with no postback, and one spooled while the device was off the broker and published by the flush once it was back, sc-143991; a refused command subscription logged, shown in the presence and retried, with a command run once the broker grants it, sc-149475; a `worker_count` from the desired topic ending the connection while the broker refuses new ones, with the presence saying `reconfiguring` until it readmits the device, sc-151163); plus `test-hermetic` (kill-and-replay), `test-config-response-cap`, and `e2e-go`, which runs the Go e2e scenarios of `test/e2e` (auto-update retries, digest checks, release channels and the rollback of a failed update, startup sweeps, event log forwarding across restarts on Windows, the install refused for a configuration without a `device_id` or with a private key in a broker certificate field, and on Windows the wedged stop and the locked directory - see "Go e2e scenarios" below). Every scenario that only needed a command to reach a device and a result to come back now runs hermetically; the live suite keeps the install, update, uninstall and service-account paths that need a real hub and engine, and `test/workflowlint` refuses a live trigger URL inside any hermetic job. Until the split one `test` job ran all of it serially - 247 steps, 27 minutes at p95 - so a failure was a step number deep in the chain, every scenario inherited the state the previous ones left, and the run took the sum of the scenarios rather than the longest. The commands the scenarios send live in one catalog, `.github/workflows/e2e-commands.json`, keyed by scenario name and platform family (`unix` for Linux and macOS, `windows`); `send-command` and `assert-log-contains` take a `scenario` input and the helper scripts a `SCENARIO` variable, so neither the workflow nor the matrix carries per-platform command text and a command cannot drift between platforms inside the workflow (sc-126318). The matrix describes an install - binary, config, log, service and script paths per platform - and nothing else; `test/workflowlint` enforces the allow-list. The workflow itself carries no platform conditions. Inside the actions, the helpers whose logic is the same everywhere (the log asserts and waits, the count and fixture scripts, config validation) are one pwsh step each, run through `.github/actions/_lib/Invoke-Elevated.ps1`, which runs the script in its own `pwsh -File` process on every platform (plain on Windows, under sudo on Linux and macOS, so a helper that ends on a native call expected to fail exits 0 everywhere rather than leaking `$LASTEXITCODE` on Windows alone) - forwarding the step's whole environment explicitly, as `NAME=VALUE` arguments to `env(1)` between `sudo` and `pwsh`, because Ubuntu 26.04's sudo-rs (which `ubuntu-latest` moved to on 2026-10-22) ignores `-E` and resets the environment, which turned every elevated helper's `LOG_FILE` null and the ubuntu half of the gate red for a reason that was not the agent (sc-129246); the workflow's own helper steps go through the `it-script` action, which does the same for `.github/workflows/it-scripts`. Those two are the only places the shared helpers branch on the platform. Actions whose logic genuinely differs per service manager or platform keep their own per-platform steps on purpose: `check-service`, `start-service`, `stop-service`, `kill-service` (`systemctl`, `launchctl`, `sc.exe`), `disrupt-connection` (`iptables`, `pfctl`, `netsh`), `provision-service-user`/`remove-service-user`, the `stub-*` launchers (`nohup` versus a detached WMI process), `install-agent`/`run-agent`/`update-as-service-user`/`run-e2e-package` (sudo versus direct invocation, the Windows-only service password), `delete-log`, `dump-agent-log`, `assert-syslog-contains` and the profile-noise pair. `test/workflowlint` pins the job list, caps every scenario job at 40 steps, and refuses `runner.os`, `matrix.os ==` and `(Unix)`/`(Windows)` twin steps in the workflow. The price of the per-job fresh install is one runner provisioning, checkout and install per scenario, about a minute each.

#### Go e2e scenarios (`test/e2e`)

The scenarios that need nothing but stubs the repository owns - the auto-update retry schedule and its recovery mid-sequence, the schedule's shape (capped, jittered, never immediate), a service stop during a backoff, the tampered- and missing-digest rejections, the release channels (a `beta` agent follows a pre-release and a `stable` one ignores it, sc-129692), the update window (a newer release is waited for until the window opens, sc-132993), the rollback of an auto-update to a release that never subscribes and the skip of that release at the next check (sc-132989), the startup script and installer sweeps, the install refused when the config endpoint answers without a `device_id` (sc-126322) or with a private key in `mqtt_ca_pem` or `mqtt_client_cert_pem` (sc-151164), and on Windows event log forwarding across a dozen restarts of the service with the source registered afresh before every other one (sc-139470), the update and uninstall that abort on a wedged `StopPending` service and the uninstall that continues past a locked directory - run as a Go test package against the real binary (sc-126321). `test/e2e` sits behind the `e2e` build tag: the config endpoint the agent installs from and the release endpoint its auto-updater polls are `httptest` servers inside the test process (the served configuration points the hub host at the loopback address with nothing listening, so the agent installs, starts and lives in its connect/backoff loop, which is all these scenarios need from it), the binary is installed as a real service and driven as a subprocess, and every wait is a bounded poll on a log-line count, a service state or a file - `sleeplint` applies. Each top-level test installs fresh and uninstalls on cleanup. Until this package the same scenarios were about ninety workflow steps across four jobs - start a fixture, capture a baseline, install, poll the log, assert through a composite action - and could only be run by dispatching the whole workflow; a scenario here runs on a developer machine in about a minute with the assertions CI makes. The `e2e-go` job compiles the package with `go test -c` as the runner user and runs the test binary elevated through the `run-e2e-package` action, one step per platform: on Linux and macOS under `sudo env` with the `E2E_*` variables passed as `NAME=VALUE` arguments (Ubuntu 26.04's sudo-rs ignores `-E`, sc-129246), directly on Windows. The run passes `-e2e.required`, so variables that fail to reach the test binary fail the job instead of skipping every scenario and reporting green - which is exactly what the first gate run did on ubuntu. It gates the merge with the hermetic jobs, since nothing in it reaches the hub or the engine.

To run one scenario locally against built binaries (the integration-test binary from `scripts/build_integration_test.ps1` is required: it is what shortens the update interval and retry schedule to seconds and honours the release-url override file):

```bash
go test -c -tags e2e -o /tmp/e2e.test ./test/e2e
sudo E2E_BINARY=./dist/rewst_agent_config.linux.bin \
     E2E_IT_BINARY=./dist/rewst_agent_config.linux.it.bin \
     E2E_ORG_ID=<org id> /tmp/e2e.test -test.v -test.run AutoUpdate
```

On Windows run the `.exe` from an elevated shell; `TestWedgedService`, `TestUninstall` and `TestEventLogForwarding` run there and skip elsewhere. The environment is `E2E_BINARY` and `E2E_IT_BINARY` (the two binaries; the tests skip when either is unset), `E2E_ORG_ID` (the installation's paths and service name), optionally `E2E_GITHUB_TOKEN`, `E2E_WEDGED_SERVICE_BINARY` (a prebuilt `test/wedgedservice`, otherwise built from the checkout) and `E2E_KEEP` (leave the installation in place after a failure). The live `auto-update` happy path, which downloads a real release from GitHub, stays in the live smoke; the sweeps scenario lost the orphan the live job produced by force-killing a running command (it seeds the stale file directly) and the Windows recovery check lost its "subscribed again" assertion (there is no hub to subscribe to), both noted on the ticket.

#### Which e2e jobs gate the merge

The merge gate is the hermetic jobs (sc-126320): `hermetic-command-timeouts`, `hermetic-output-bounds`, `hermetic-timeout-composition`, `hermetic-connection`, `hermetic-child-process`, `hermetic-postback-spool`, `hermetic-postback-ca`, `hermetic-journal`, `hermetic-clock-step`, `hermetic-runtime-settings`, `hermetic-fleet-health`, `hermetic-proxy`, `hermetic-log-rotation`, `hermetic-generic-broker`, `hermetic-results-topic`, `test-hermetic`, `test-config-response-cap` and `e2e-go`. Nothing in them leaves the runner except to GitHub, so a red one is the agent (or the harness), never the engine's ceiling, an expired integration token or the hub's daily message quota - and they run in parallel in about ten minutes. The `live-*` jobs are a **smoke**: they still install from the Rewst config endpoint and exercise the install, update, uninstall and service-account paths against the real IoT Hub and engine, but they carry `continue-on-error`, so their red no longer fails the run; each one writes its outcome to the run's job summary through the `smoke-summary` action so a persistent problem stays visible. A red smoke is read first against the engine-side signatures the suite has met - a config response with no `device_id` (the hub's daily quota, `IotHubQuotaExceeded` on the Rewst side, or an expired integration token), a 408 at the engine's ceiling, the transient 404 "Workflow was not found", a foreign command from the on-connect automation - and only then against the branch. The demotion was made before the 20-run soak sc-117887 planned: `test-hermetic` had been green in every run that reached it since 2026-10-07 except one (a harness fault from collapsing the actions, not the agent), about twelve runs, and the live chain had meanwhile been red for a whole day on the hub quota alone, so the live suite was blocking merges for reasons the agent could not fix while the hermetic jobs were the only signal that could. `test/workflowlint` enforces the split: every `live-*` job carries `continue-on-error: true` and a `smoke-summary` step, and no other job may carry `continue-on-error`, so a real regression in a gating job cannot be waved through. The IoT Hub budget this frees is real: on the F1 tier a full `os=all` run spends roughly a quarter of the daily quota (resets 00:00 UTC), and a hermetic-only verification spends none.


Every job in `e2e.yml` carries a `timeout-minutes` set to roughly twice the p95 of its duration over the last 20 runs (measured 2026-09-28: the pre-split `test` job 27.4 min → 55, `test-service-user` 3.7 → 10, `test-config-response-cap` 1.2 → 5, `build-integration-test` 1.1 → 10 with cold-cache headroom, `set-matrix` 0.3 → 5; the reusable `build.yml` job carries 15 because Staging and Release reuse it). The scenario jobs the split produced start on provisional bounds (25-30 minutes, each well above the slowest scenario it holds) and are re-measured from their first runs. Without a bound a hung step ran to GitHub's six-hour default and, under the `integration-test` concurrency group, held every dispatch behind it (sc-117886). Every step that waits on something outside the runner - the agent binary, the engine, a stub server, a log line - also carries its own bound above its internal one (the `e2e-setup` step 20 - below every scenario job's bound, so a hung install is attributed to the step - `send-command` 20, fixture actions that set up Go and build a stub 15 - `setup-go`'s cache restore alone has taken over five minutes on a Windows runner - `run-agent` 10, waits and assertions 5-6), so a hang is attributed to a named step in the job summary rather than to the job. Re-measure with `gh run list --workflow e2e.yml --limit 20` and the per-job `startedAt`/`completedAt` when the suite grows; a job that trips its bound on a healthy run is the signal to raise it, and the guard below keeps the bounds present.

`test/workflowlint` guards the workflow file itself under the same `go test ./...`: no matrix variable may be spliced into the agent's arguments (a Windows-only `--disable-agent-postback` used to ride along in one and was inherited by seven unrelated update steps, so five scenarios silently ran with the agent postback disabled on Windows alone - sc-117885), and `--disable-agent-postback` may appear in exactly one, Windows-only, step: the one that verifies it. It also requires every job (including `build.yml`'s) to carry `timeout-minutes`, every step that waits on an external system to carry its own, and every `curl` under `.github/` to pass `--max-time` (sc-117886).

**Platform-Specific Tests**: Test OS-specific functionality
- Windows service management
- Linux systemd integration
- macOS launchd integration
- System information collection

### Writing Tests

When contributing new code, ensure:

1. **Test coverage**: Aim for >80% coverage for new code
2. **Table-driven tests**: Use for multiple test cases
   ```go
   tests := []struct {
       name     string
       input    string
       expected string
   }{
       {"case1", "input1", "expected1"},
       {"case2", "input2", "expected2"},
   }
   ```
3. **Clean up resources**: Use `t.TempDir()` and `defer` statements
4. **Avoid flaky tests**: Use proper synchronization and timeouts
5. **Mock external dependencies**: Don't rely on network or filesystem in unit tests

### CI/CD

Tests run automatically on:
- Every pull request
- Every push to main branch
- Pre-release validation

**GitHub Actions Workflows:**
- `.github/workflows/test.yml` - Runs test suite
- `.github/workflows/coverage.yml` - Validates coverage threshold

**Pull requests must:**
- ✅ Pass all tests
- ✅ Maintain ≥80% coverage
- ✅ Pass all linters
- ✅ Pass CodeQL security scanning

## Code Quality and Linting

Agent Smith uses [golangci-lint](https://golangci-lint.run/) for strict security and code formatting enforcement, and [govulncheck](https://go.dev/doc/security/vuln/) for known vulnerabilities in the code it ships (sc-143990).

- **gosec** runs with golangci-lint on the shipped code; tests and the fixtures under `test/` are excluded (`.golangci.yml`). A finding that is by design - the agent runs the scripts it is sent and reads files it owns - is suppressed at its line with `//nolint:gosec // <rule>: <why it is safe>`, never by turning the rule off.
- **govulncheck** fails on a vulnerability the code calls. One in a package that is imported but not reached, or in a module that is required but not imported, is printed but doesn't fail.

### Running Locally

#### **Install golangci-lint:**

See this [guide](https://golangci-lint.run/docs/welcome/install/local/) to learn how to install golangci-lint on your local machine. CI runs v2.15.0 (`.github/workflows/lint.yml`). A golangci-lint built with an older Go than the one `go.mod` names cannot load this module, so use v2.15.0 or later, or build it with Go 1.27.

#### **Run linter:**
```bash
golangci-lint run
```

#### **Auto-fix formatting:**
```bash
golangci-lint run --fix
```

#### **Check for known vulnerabilities:**

govulncheck is pinned by `go.mod`'s `tool` block. Scan each platform, since build tags pick its files:
```bash
GOOS=linux go tool govulncheck ./...
```
`go tool` builds for `GOOS`, so to scan another platform, build govulncheck for your machine first:
```bash
go build -o ./govulncheck golang.org/x/vuln/cmd/govulncheck
GOOS=windows ./govulncheck ./...
```

### CI/CD

Every pull request to `main` runs:
- **Lint** (`lint.yml`): golangci-lint, gosec included, on Windows, Linux and macOS.
- **Security** (`security.yml`): govulncheck for `GOOS=linux`, `windows` and `darwin`. It also runs every Monday on `main`, so an advisory against code already shipped turns up without a pull request.
- **Test** (`test.yml`) and **Coverage** (`coverage.yml`).
- **CodeQL** (`Analyze (go)`, `Analyze (actions)`): GitHub's default code-scanning setup, configured in the repository settings rather than in `.github/`.

Dependabot (`.github/dependabot.yml`) opens weekly update pull requests for the Go modules (including the tools `go.mod`'s `tool` block pins), the GitHub Actions and the Python packages CI installs.

## Contributing
Contributions are always welcome. Please submit a PR!

Please use commitizen to format the commit messages. After staging your changes, you can commit the changes with this command.

```
cz commit
```

## License

Agent Smith is licensed under `GNU GENERAL PUBLIC LICENSE`. See license file for details.
