module github.com/RewstApp/agent-smith-go

go 1.27.4

require (
	github.com/eclipse/paho.mqtt.golang v1.5.2
	github.com/google/uuid v1.6.0
	// GO-2026-6278 (weak random source for the WebSocket mask key) is fixed only
	// in this untagged commit; move to the first tag after v1.5.3 once there is one.
	github.com/gorilla/websocket v1.5.4-0.20240701034025-d67f41855da4
	github.com/hashicorp/go-hclog v1.6.3
	github.com/hashicorp/go-plugin v1.8.0
	github.com/shirou/gopsutil/v4 v4.26.11
	golang.org/x/net v0.64.0
	golang.org/x/sys v0.51.0
	golang.org/x/text v0.44.0
)

require (
	github.com/cpuguy83/go-md2man/v2 v2.0.2 // indirect
	github.com/ebitengine/purego v0.11.3 // indirect
	github.com/fatih/color v1.13.0 // indirect
	github.com/go-ole/go-ole v1.3.0 // indirect
	github.com/golang/protobuf v1.5.4 // indirect
	github.com/hashicorp/yamux v0.1.2 // indirect
	github.com/lufia/plan9stats v0.0.0-20211012122336-39d0f177ccd0 // indirect
	github.com/mattn/go-colorable v0.1.12 // indirect
	github.com/mattn/go-isatty v0.0.17 // indirect
	github.com/nfnt/resize v0.0.0-20180221191011-83c6a9932646 // indirect
	github.com/oklog/run v1.1.0 // indirect
	github.com/power-devops/perfstat v0.0.0-20260916203055-22a1a467d9f0 // indirect
	github.com/russross/blackfriday/v2 v2.1.0 // indirect
	github.com/tc-hib/go-winres v0.3.3 // indirect
	github.com/tc-hib/winres v0.2.1 // indirect
	github.com/tklauser/go-sysconf v0.4.0 // indirect
	github.com/tklauser/numcpus v0.12.0 // indirect
	github.com/urfave/cli/v2 v2.25.7 // indirect
	github.com/xrash/smetrics v0.0.0-20201216005158-039620a65673 // indirect
	github.com/yusufpapurcu/wmi v1.2.4 // indirect
	// Only go-winres (the tool block) uses x/image, through x/image/bmp; nothing
	// in the agent binary does. Raised from the v0.12.0 go-winres asks for, which
	// Dependabot flags for GHSA-9phm-fm57-rhg8, GHSA-44p7-9xx4-hf2g and
	// GHSA-q675-qj96-32m9 (all x/image/tiff) (sc-144409).
	golang.org/x/image v0.48.0 // indirect
	golang.org/x/mod v0.43.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/telemetry v0.0.0-20261116191925-e77a43154acb // indirect
	golang.org/x/tools v0.53.0 // indirect
	golang.org/x/vuln v1.10.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260526163538-3dc84a4a5aaa // indirect
	google.golang.org/grpc v1.83.2 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
)

tool (
	github.com/tc-hib/go-winres
	golang.org/x/vuln/cmd/govulncheck
)
