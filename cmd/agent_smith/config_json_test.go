package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/utils"
)

const configJSONOrg = "43fb08b0-92cf-462a-924d-0b6be7a43a48"

// writeConfigDoc writes a configuration document to a temp file.
func writeConfigDoc(t *testing.T, doc string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent-config.json")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// captureStdout runs fn with os.Stdout redirected and returns what it wrote:
// config mode logs to stdout.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()
	defer func() { os.Stdout = orig }()
	fn()
	_ = w.Close()
	os.Stdout = orig
	return <-done
}

// savedConfig points the test filesystem's writes at a capture of the
// config file runConfig saves.
func savedConfig(params *configContext) *[]byte {
	var saved []byte
	params.FS.(*mockFileSystem).writeFileFunc = func(path string, data []byte, _ os.FileMode) error {
		if strings.Contains(filepath.Base(path), "config.json") {
			saved = data
		}
		return nil
	}
	return &saved
}

func jsonParams(path string) *configContext {
	params := newBaseConfigParams("")
	params.ConfigUrl, params.ConfigSecret = "", ""
	params.ConfigJSON = path
	return params
}

func TestConfigJSONFlag(t *testing.T) {
	base := []string{"--org-id", configJSONOrg}
	cases := []struct {
		name   string
		args   []string
		errHas string
	}{
		{name: "a file alone", args: []string{"--config-json", "/tmp/c.json"}},
		{name: "stdin", args: []string{"--config-json", "-"}},
		{
			name:   "with --config-url",
			args:   []string{"--config-json", "/tmp/c.json", "--config-url", "https://c"},
			errHas: "config-json replaces config-url and config-secret",
		},
		{
			name:   "with --config-secret",
			args:   []string{"--config-json", "-", "--config-secret", "s"},
			errHas: "config-json replaces config-url and config-secret",
		},
		{name: "neither", args: nil, errHas: "missing config-url"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			params, err := newConfigContext(append(base, tc.args...), nil, nil, nil, nil)
			switch {
			case tc.errHas == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.errHas == "" && params.ConfigJSON == "":
				t.Fatal("the path was not kept")
			case tc.errHas != "" && (err == nil || !strings.Contains(err.Error(), tc.errHas)):
				t.Fatalf("error %v, want one containing %q", err, tc.errHas)
			}
		})
	}
}

// A document installs as a fetched one does: the configuration saved, with
// the install flags applied over it.
func TestRunConfig_FromAFile(t *testing.T) {
	params := jsonParams(writeConfigDoc(t, validConfigResponseBody("test-org")))
	params.LoggingLevel = string(utils.Debug)
	saved := savedConfig(params)

	out := captureStdout(t, func() {
		if err := runConfig(params); err != nil {
			t.Errorf("install from a file: %v", err)
		}
	})

	var device agent.Device
	if err := json.Unmarshal(*saved, &device); err != nil {
		t.Fatalf("saved config: %v (%q)", err, *saved)
	}
	if device.DeviceId != "device-123" || device.SharedAccessKey != "key123" ||
		device.LoggingLevel != utils.Debug {
		t.Errorf("saved %+v, want the file's device with the flag's logging level", device)
	}
	if !strings.Contains(out, `Read configuration: source="file `) {
		t.Errorf("the log does not name the file as the source:\n%s", out)
	}
}

// stdin, so the device key need not touch the disk.
func TestRunConfig_FromStdin(t *testing.T) {
	params := jsonParams("-")
	params.stdin = strings.NewReader(validConfigResponseBody("test-org"))
	saved := savedConfig(params)

	out := captureStdout(t, func() {
		if err := runConfig(params); err != nil {
			t.Errorf("install from stdin: %v", err)
		}
	})
	if !strings.Contains(string(*saved), `"device_id": "device-123"`) {
		t.Errorf("saved %q", *saved)
	}
	if !strings.Contains(out, "source=stdin") {
		t.Errorf("the log does not name stdin as the source:\n%s", out)
	}
}

// The document's errors are the endpoint path's, word for word.
func TestRunConfig_FromAFileFailsLikeTheEndpoint(t *testing.T) {
	for _, body := range []string{
		`{"configuration": {}}`,
		`{"configuration": {"device_id": "d", "rewst_engine_host": "e"}}`,
		`not json`,
	} {
		srv := newConfigServer(t, http.StatusOK, body)
		endpointErr := runConfig(newBaseConfigParams(srv.URL))
		srv.Close()

		var fileErr error
		captureStdout(t, func() { fileErr = runConfig(jsonParams(writeConfigDoc(t, body))) })
		if endpointErr == nil || fileErr == nil || fileErr.Error() != endpointErr.Error() {
			t.Errorf("for %s: from the file %v, from the endpoint %v", body, fileErr, endpointErr)
		}
	}
}

func TestRunConfig_AMissingOrOversizedFileIsRefused(t *testing.T) {
	var err error
	captureStdout(t, func() {
		err = runConfig(jsonParams(filepath.Join(t.TempDir(), "absent.json")))
	})
	if err == nil || !strings.Contains(err.Error(), "failed to read configuration from file ") {
		t.Errorf("a missing file: %v", err)
	}

	big := writeConfigDoc(t, strings.Repeat(" ", int(maxConfigResponseSize)+1))
	captureStdout(t, func() { err = runConfig(jsonParams(big)) })
	if err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed size") {
		t.Errorf("an oversized file: %v", err)
	}
}

// The configuration is logged only redacted: the key from the document never
// reaches the install's output.
func TestRunConfig_FromAFileLogsNoSecret(t *testing.T) {
	doc, _ := json.Marshal(fetchConfigurationResponse{Configuration: agent.Device{
		DeviceId:        "device-123",
		RewstOrgId:      "test-org",
		RewstEngineHost: "engine.example.com",
		SharedAccessKey: "c2VjcmV0LWRldmljZS1rZXk=",
		AzureIotHubHost: "hub.example.com",
	}})
	params := jsonParams(writeConfigDoc(t, string(doc)))
	saved := savedConfig(params)
	out := captureStdout(t, func() {
		if err := runConfig(params); err != nil {
			t.Errorf("install: %v", err)
		}
	})
	if strings.Contains(out, "c2VjcmV0LWRldmljZS1rZXk=") {
		t.Errorf("the device key reached the install log:\n%s", out)
	}
	if !strings.Contains(string(*saved), "c2VjcmV0LWRldmljZS1rZXk=") {
		t.Error("the key must still be saved in the owner-only config file")
	}
}
