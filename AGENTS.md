# Agent Smith Architecture

This document provides technical details about Agent Smith's architecture and client system deployment. For installation instructions and user guides, see [README.md](README.md).

## Keeping the docs current (for agents changing this repository)

`README.md` is the operator's reference and must describe how to configure and run the agent as the code on `main` behaves. A change that adds, removes or changes a flag, a `config.json` key or config-response field, an install or connection step, a wire format, a device-twin setting, a diagnostic check or what the agent connects to updates the README in the same change, checked against the code rather than memory: the "Configuration Options" flag list, the steps of "Connecting Agent Smith to your workflow or server" (including "Or: your own MQTT broker" and the minimal config endpoint), the overview ("Prerequisites", "Features", "How It Works"), and the feature's own section. This document's overview is kept in step with it. `CLAUDE.md`'s "Keeping the README current" lists where each kind of change goes.

## Overview

Agent Smith is a lightweight, cross-platform agent that enables remote command execution through Rewst workflows. Each agent connects over MQTT to its command gateway - Azure IoT Hub by default, or any MQTT 3.1.1 broker you run (`"broker": "mqtt"`, sc-139471) - receives commands, executes them locally, and posts the results back over HTTPS - or, on your own broker with `mqtt_results_topic` set (sc-143991), publishes them to that topic at QoS 1 instead. It reports its version, health and running commands in IoT Hub's device twin, or as a retained message on your broker's `mqtt_reported_topic`, with its presence (and an MQTT last will) on `mqtt_status_topic` (sc-143992). Its runtime settings come from the twin's desired properties, or from one retained document on your broker's `mqtt_desired_topic` (sc-143995).

## Agent Architecture

### Core Components

- **Agent Service**: Main process that handles MQTT communication and command execution
- **Configuration System**: Device credentials, MQTT endpoints, and logging settings
- **Command Interpreters**: Platform-specific execution engines (PowerShell/Bash)
- **Plugin System**: Extensible notification and integration framework
- **System Integration**: Service management and system information collection

### Communication Flow

```
Rewst Platform → Azure IoT Hub or your MQTT broker → Agent Smith → Local System
      ↑                                                                  ↓
Results ← HTTPS postback (or mqtt_results_topic) ← Agent Smith ← Command Execution
```

1. **Connection**: Agent establishes a TLS MQTT connection to IoT Hub (8883, falling back to WebSocket on 443) or to the broker `mqtt_broker_url` names
2. **Message Reception**: Receives JSON commands on `devices/{device_id}/messages/devicebound/#` (IoT Hub) or `mqtt_command_topic` (default `agents/{device_id}/commands`)
3. **Command Execution**: Runs commands using appropriate interpreter (PowerShell/Bash)
4. **Result Posting**: Sends execution results back via HTTP webhook to Rewst platform, or publishes them to the generic broker's `mqtt_results_topic` as `{"post_id": ..., "result": ...}`, through the same retry and spool
5. **State Reporting**: Keeps the device twin's reported properties current on IoT Hub; on a generic broker publishes the same document whole and retained to `mqtt_reported_topic`, and online/stopped/lost to `mqtt_status_topic` (the install writes the defaults `agents/{device_id}/reported` and `.../status` into `config.json`; an empty field is off)
6. **Runtime Settings**: Applies the allow-listed settings from the twin's desired properties, or from the retained document on `mqtt_desired_topic` (default `agents/{device_id}/desired`, written by the install like the two above), persists them to `config.json` and acknowledges each in the reported document's `settings_ack`
7. **Reconnection**: Automatic reconnection with exponential backoff on connection loss

## Client System Deployment

Agent Smith deploys differently based on the operating system, with organization-specific directory structures.

### Windows Deployment

**Installation Paths** (`internal/agent/installation_windows.go:11-57`):
- **Program Directory**: `%PROGRAMFILES%\RewstRemoteAgent\{ORG_ID}\`
- **Data Directory**: `%PROGRAMDATA%\RewstRemoteAgent\{ORG_ID}\`  
- **Scripts Directory**: `%SYSTEMDRIVE%\RewstRemoteAgent\scripts\{ORG_ID}\`

**Key Files**:
- **Executable**: `agent_smith.win.exe` in Program Directory
- **Configuration**: `config.json` in Data Directory
- **Logs**: `rewst_agent.log` in Data Directory
- **Service Name**: `RewstRemoteAgent_{ORG_ID}`

### Linux Deployment

**Installation Paths** (`internal/agent/installation_linux.go:11-57`):
- **Program Directory**: `/usr/local/bin/rewst_remote_agent/{ORG_ID}/`
- **Data Directory**: `/etc/rewst_remote_agent/{ORG_ID}/`
- **Scripts Directory**: `/etc/rewst_remote_agent/{ORG_ID}/scripts/` (the data directory's `scripts`, `0700`)

**Key Files**:
- **Executable**: `agent_smith.linux.bin` in Program Directory
- **Configuration**: `config.json` in Data Directory
- **Logs**: `rewst_agent.log` in Data Directory
- **Service Name**: `rewst_remote_agent_{ORG_ID}`

### macOS Deployment

macOS 13 Ventura or later: the release binaries are built with Go 1.27, which requires it (sc-143989).

**Installation Paths** (`internal/agent/installation_darwin.go:11-57`):
- **Program Directory**: `/usr/local/bin/rewst_remote_agent/{ORG_ID}/`
- **Data Directory**: `/Library/Application Support/rewst_remote_agent/{ORG_ID}/`
- **Scripts Directory**: `/Library/Application Support/rewst_remote_agent/{ORG_ID}/scripts/` (the data directory's `scripts`, `0700`)

**Key Files**:
- **Executable**: `agent_smith.mac-os.bin` in Program Directory
- **Configuration**: `config.json` in Data Directory
- **Logs**: `rewst_agent.log` in Data Directory
- **Service Name**: `io.rewst.remote_agent_{ORG_ID}`

## Configuration Structure

The agent uses a JSON configuration file (`config.json`, `0600`) containing, among others:

```json
{
  "device_id": "unique-device-identifier",
  "rewst_org_id": "organization-id",
  "rewst_engine_host": "engine.rewst.io",
  "broker": "",
  "shared_access_key": "azure-iot-hub-key",
  "azure_iot_hub_host": "hub.azure-devices.net",
  "logging_level": "info|warn|error|debug|off",
  "syslog": true|false,
  "plugins": [
    {
      "name": "plugin-name",
      "executable_path": "/path/to/plugin"
    }
  ]
}
```

`broker` selects the gateway: empty or `"azure_iot_hub"` uses `shared_access_key` and `azure_iot_hub_host`; `"mqtt"` uses `mqtt_broker_url`, `mqtt_username`/`mqtt_password` and/or `mqtt_client_cert_pem`/`mqtt_client_key_pem`, `mqtt_ca_pem` and `mqtt_command_topic` instead, publishes to `mqtt_results_topic`, `mqtt_reported_topic` and `mqtt_status_topic` when they are set, and reads its runtime settings from `mqtt_desired_topic` when it is. Results posted over HTTPS go to `rewst_engine_host` or the `postback_url` template, checked against the system trust store plus `postback_ca_pem`. The full list of keys - which the config endpoint supplies, which the install flags set, and which the device twin can change - is step 3 of the README's "Connecting Agent Smith to your workflow or server".

## System Information Collection

Agent Smith collects comprehensive system information (`internal/agent/host.go:16-98`):

**Hardware & OS**:
- Hostname, MAC address, operating system
- CPU model, RAM capacity
- Agent version and installation paths

**Directory Services Integration**:
- Active Directory domain membership
- Domain controller detection
- Azure AD (Entra) domain information
- Entra Connect server detection

## Plugin System

### Plugin Architecture

Plugins extend agent functionality through HashiCorp's go-plugin framework (`plugins/loader.go:87-127`):

- **Plugin Interface**: RPC-based communication via `shared.Notifier` interface
- **Lifecycle Management**: Automatic loading, execution, and cleanup
- **Multi-Plugin Support**: Multiple plugins can run simultaneously
- **Error Isolation**: Plugin failures don't crash the main agent

### Plugin Communication

```go
type Notifier interface {
    Notify(message string) error
}
```

**Notification Events**:
- `AgentStarted`: Agent initialization complete
- `AgentStatus:Online`: Successfully connected to MQTT
- `AgentStatus:Offline`: Connection lost
- `AgentStatus:Reconnecting`: Attempting reconnection
- `AgentStatus:Stopped`: Agent shutdown
- `AgentReceivedMessage:{payload}`: Command received

### Plugin Deployment

Plugins are standalone executables deployed alongside the agent:
- **Location**: Specified in agent configuration `plugins[].executable_path`
- **Execution**: Launched as separate processes with RPC communication
- **Security**: Isolated execution with magic cookie authentication

## Command Execution

### Interpreter Selection

Commands execute using platform-appropriate interpreters (`internal/interpreter/common.go:109-121`):

- **Windows**: Windows PowerShell (`powershell.exe`) by default
- **Linux/macOS**: Bash by default
- **Override**: `"interpreter_override": "pwsh"` (case-insensitive) runs the script with PowerShell 7 on any platform; any other value selects the default

### Execution Flow

1. **Message Parsing**: JSON command deserialized from MQTT payload
2. **Interpreter Selection**: Platform detection or explicit override
3. **Command Execution**: Shell command execution with output capture
4. **Result Formatting**: JSON response with stdout, stderr, and exit code
5. **Postback**: HTTP POST to Rewst webhook endpoint (or a QoS 1 publish to `mqtt_results_topic`)

### Security Considerations

- **Isolation**: Commands run in separate process contexts
- **Logging**: All command execution logged for audit
- **Authentication**: MQTT connection authenticated with IoT Hub's SAS token, or a generic broker's username and password and/or client certificate
- **Transport**: Encrypted MQTT and HTTPS communication

## Service Management

Each platform uses native service management:

- **Windows**: Windows Service Manager
- **Linux**: systemd service
- **macOS**: launchd service

Services run with appropriate system privileges to enable comprehensive system management and command execution.

## Monitoring and Observability

### Logging System

- **Structured Logging**: hclog text lines with key=value context
- **Log Levels**: Configurable verbosity (info, warn, error, debug, off)
- **Multiple Outputs**: File-based logging with optional forwarding to syslog or the Windows event log
- **Rotation**: In-process, at `log_max_bytes` (10 MiB) keeping `log_max_files` (5) copies, optionally gzipped (`log_compress`)

### Status Reporting

- **Connection Status**: Real-time MQTT connection state
- **Command Execution**: Success/failure status and execution time
- **System Health**: Resource usage and service status
- **Plugin Status**: Individual plugin health and error states
- **Certificate Expiry**: A generic broker's client certificate and private CA, and the postback's `postback_ca_pem`, are warned about 30 days before they expire (log, the health object's `certificates`, `--diagnostic`), since an agent whose certificate expired can no longer receive the reinstall that replaces it

## Operational Modes

For detailed installation and usage instructions, refer to the [README.md](README.md). The agent supports five operational modes:

### Installation Mode
Fetches the device configuration from the config endpoint (`--config-url`, `--config-secret`, `--org-id`) - or reads the same document from a file or stdin with `--config-json` - writes `config.json` and installs and starts the service.

### Update Mode
`--update --org-id`: replaces the installed executable with this one and applies the given flags to `config.json`, keeping everything else; the auto-updater runs it too.

### Diagnostic Mode
`--diagnostic`: an interactive menu of checks, or `--bundle` for a redacted support zip and `--json` for a machine-readable report.

### Service Mode  
Main operational mode as system service that connects to MQTT and processes commands with automatic reconnection.

### Uninstall Mode
Cleanly removes agent service, configuration files, and service registration.