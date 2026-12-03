package agent

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/utils"
)

func intPtr(v int) *int { return &v }

func TestResolvedWorkerCount(t *testing.T) {
	tests := []struct {
		name   string
		value  *int
		expect int
	}{
		{"unset falls back to default", nil, DefaultWorkerCount},
		{"zero falls back to default", intPtr(0), DefaultWorkerCount},
		{"negative falls back to default", intPtr(-5), DefaultWorkerCount},
		{"positive override honored", intPtr(25), 25},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Device{WorkerCount: tt.value}
			if got := d.ResolvedWorkerCount(); got != tt.expect {
				t.Errorf("ResolvedWorkerCount() = %d, want %d", got, tt.expect)
			}
		})
	}
}

func TestResolvedCommandTimeout(t *testing.T) {
	tests := []struct {
		name    string
		value   *int
		expectD time.Duration
	}{
		{"unset falls back to default", nil, DefaultCommandTimeout},
		{"zero falls back to default", intPtr(0), DefaultCommandTimeout},
		{"negative falls back to default", intPtr(-30), DefaultCommandTimeout},
		{"positive override honored", intPtr(45), 45 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Device{CommandTimeoutSeconds: tt.value}
			got := d.ResolvedCommandTimeout()
			if got != tt.expectD {
				t.Errorf("ResolvedCommandTimeout() = %v, want %v", got, tt.expectD)
			}
		})
	}
}

// TestResolvedCommandTimeoutOverride verifies the ldflags-injected override
// (used only by the integration test binary) shrinks the default fallback
// timeout, but — unlike sasTokenLifetimeOverrideStr — never overrides an
// explicit per-device command_timeout_seconds.
func TestResolvedCommandTimeoutOverride(t *testing.T) {
	orig := defaultCommandTimeoutOverrideStr
	t.Cleanup(func() { defaultCommandTimeoutOverrideStr = orig })

	// A valid override replaces the default when unconfigured.
	defaultCommandTimeoutOverrideStr = "5s"
	unconfigured := Device{}
	if got := unconfigured.ResolvedCommandTimeout(); got != 5*time.Second {
		t.Errorf("with override set, ResolvedCommandTimeout() = %v, want %v", got, 5*time.Second)
	}

	// An explicit per-device value still wins over the override.
	configured := Device{CommandTimeoutSeconds: intPtr(45)}
	if got := configured.ResolvedCommandTimeout(); got != 45*time.Second {
		t.Errorf(
			"with override set but timeout configured, ResolvedCommandTimeout() = %v, want %v",
			got,
			45*time.Second,
		)
	}

	// An invalid or non-positive override is ignored, falling back to the default.
	for _, bad := range []string{"not-a-duration", "0s", "-5s"} {
		defaultCommandTimeoutOverrideStr = bad
		if got := unconfigured.ResolvedCommandTimeout(); got != DefaultCommandTimeout {
			t.Errorf(
				"with invalid override %q, ResolvedCommandTimeout() = %v, want %v",
				bad,
				got,
				DefaultCommandTimeout,
			)
		}
	}

	// An empty override (production build) uses normal resolution.
	defaultCommandTimeoutOverrideStr = ""
	if got := unconfigured.ResolvedCommandTimeout(); got != DefaultCommandTimeout {
		t.Errorf(
			"with empty override, ResolvedCommandTimeout() = %v, want %v",
			got,
			DefaultCommandTimeout,
		)
	}
}

func TestResolvedMessageQueueSize(t *testing.T) {
	tests := []struct {
		name   string
		value  *int
		expect int
	}{
		{"unset falls back to default", nil, DefaultMessageQueueSize},
		{"zero falls back to default", intPtr(0), DefaultMessageQueueSize},
		{"negative falls back to default", intPtr(-1), DefaultMessageQueueSize},
		{"positive override honored", intPtr(500), 500},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Device{MessageQueueSize: tt.value}
			if got := d.ResolvedMessageQueueSize(); got != tt.expect {
				t.Errorf("ResolvedMessageQueueSize() = %d, want %d", got, tt.expect)
			}
		})
	}
}

func TestResolvedPostbackMaxAttempts(t *testing.T) {
	tests := []struct {
		name   string
		value  *int
		expect int
	}{
		{"unset falls back to default", nil, DefaultPostbackMaxAttempts},
		{"zero falls back to default", intPtr(0), DefaultPostbackMaxAttempts},
		{"negative falls back to default", intPtr(-3), DefaultPostbackMaxAttempts},
		{"positive override honored", intPtr(10), 10},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Device{PostbackMaxAttempts: tt.value}
			if got := d.ResolvedPostbackMaxAttempts(); got != tt.expect {
				t.Errorf("ResolvedPostbackMaxAttempts() = %d, want %d", got, tt.expect)
			}
		})
	}
}

func TestResolvedLogMaxBytes(t *testing.T) {
	tests := []struct {
		name   string
		value  *int
		expect int
	}{
		{"unset falls back to default", nil, DefaultLogMaxBytes},
		{"zero falls back to default", intPtr(0), DefaultLogMaxBytes},
		{"negative falls back to default", intPtr(-1), DefaultLogMaxBytes},
		{"positive override honored", intPtr(4096), 4096},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Device{LogMaxBytes: tt.value}
			if got := d.ResolvedLogMaxBytes(); got != tt.expect {
				t.Errorf("ResolvedLogMaxBytes() = %d, want %d", got, tt.expect)
			}
		})
	}
}

func TestResolvedLogMaxFiles(t *testing.T) {
	tests := []struct {
		name   string
		value  *int
		expect int
	}{
		{"unset falls back to default", nil, DefaultLogMaxFiles},
		{"zero falls back to default", intPtr(0), DefaultLogMaxFiles},
		{"negative falls back to default", intPtr(-3), DefaultLogMaxFiles},
		{"positive override honored", intPtr(2), 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Device{LogMaxFiles: tt.value}
			if got := d.ResolvedLogMaxFiles(); got != tt.expect {
				t.Errorf("ResolvedLogMaxFiles() = %d, want %d", got, tt.expect)
			}
		})
	}
}

func TestResolvedMaxOutputBytes(t *testing.T) {
	tests := []struct {
		name   string
		value  *int
		expect int
	}{
		{"unset falls back to default", nil, DefaultMaxOutputBytes},
		{"zero falls back to default", intPtr(0), DefaultMaxOutputBytes},
		{"negative falls back to default", intPtr(-1024), DefaultMaxOutputBytes},
		{"positive override honored", intPtr(1024), 1024},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Device{MaxOutputBytes: tt.value}
			if got := d.ResolvedMaxOutputBytes(); got != tt.expect {
				t.Errorf("ResolvedMaxOutputBytes() = %d, want %d", got, tt.expect)
			}
		})
	}
}

func TestSasTokenLifetime(t *testing.T) {
	tests := []struct {
		name   string
		value  *int
		expect time.Duration
	}{
		{"unset falls back to default", nil, utils.DefaultSasTokenLifetime},
		{"zero falls back to default", intPtr(0), utils.DefaultSasTokenLifetime},
		{"negative falls back to default", intPtr(-6), utils.DefaultSasTokenLifetime},
		{"positive override honored", intPtr(12), 12 * time.Hour},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Device{SasTokenLifetimeHours: tt.value}
			if got := d.SasTokenLifetime(); got != tt.expect {
				t.Errorf("SasTokenLifetime() = %v, want %v", got, tt.expect)
			}
		})
	}
}

// TestSasTokenLifetimeOverride verifies the ldflags-injected override (used only
// by the integration test binary) forces a short lifetime and takes precedence
// over the config-driven sas_token_lifetime_hours, while an empty or invalid
// override leaves normal resolution intact.
func TestSasTokenLifetimeOverride(t *testing.T) {
	orig := sasTokenLifetimeOverrideStr
	t.Cleanup(func() { sasTokenLifetimeOverrideStr = orig })

	// A valid override wins even over an explicit per-device lifetime.
	sasTokenLifetimeOverrideStr = "90s"
	d := Device{SasTokenLifetimeHours: intPtr(12)}
	if got := d.SasTokenLifetime(); got != 90*time.Second {
		t.Errorf("with override set, SasTokenLifetime() = %v, want %v", got, 90*time.Second)
	}

	// An invalid or non-positive override is ignored, falling back to normal
	// resolution (here the per-device value).
	for _, bad := range []string{"not-a-duration", "0s", "-5s"} {
		sasTokenLifetimeOverrideStr = bad
		if got := d.SasTokenLifetime(); got != 12*time.Hour {
			t.Errorf(
				"with invalid override %q, SasTokenLifetime() = %v, want %v",
				bad,
				got,
				12*time.Hour,
			)
		}
	}

	// An empty override (production build) uses normal resolution.
	sasTokenLifetimeOverrideStr = ""
	if got := d.SasTokenLifetime(); got != 12*time.Hour {
		t.Errorf("with empty override, SasTokenLifetime() = %v, want %v", got, 12*time.Hour)
	}
}

func TestResolvedPostbackBaseRetryBackoff(t *testing.T) {
	tests := []struct {
		name   string
		value  *int
		expect time.Duration
	}{
		{"unset falls back to default", nil, DefaultPostbackBaseRetryBackoff},
		{"zero falls back to default", intPtr(0), DefaultPostbackBaseRetryBackoff},
		{"negative falls back to default", intPtr(-2), DefaultPostbackBaseRetryBackoff},
		{"positive override honored", intPtr(5), 5 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Device{PostbackBaseRetryBackoffSeconds: tt.value}
			if got := d.ResolvedPostbackBaseRetryBackoff(); got != tt.expect {
				t.Errorf("ResolvedPostbackBaseRetryBackoff() = %v, want %v", got, tt.expect)
			}
		})
	}
}

func TestMqttSubscribeTimeout(t *testing.T) {
	tests := []struct {
		name   string
		value  *int
		expect time.Duration
	}{
		{"unset falls back to default", nil, utils.DefaultMqttSubscribeTimeout},
		{"zero falls back to default", intPtr(0), utils.DefaultMqttSubscribeTimeout},
		{"negative falls back to default", intPtr(-5), utils.DefaultMqttSubscribeTimeout},
		{"positive override honored", intPtr(45), 45 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Device{MqttSubscribeTimeoutSeconds: tt.value}
			if got := d.MqttSubscribeTimeout(); got != tt.expect {
				t.Errorf("MqttSubscribeTimeout() = %v, want %v", got, tt.expect)
			}
		})
	}
}

func TestMqttConnectTimeout(t *testing.T) {
	tests := []struct {
		name   string
		value  *int
		expect time.Duration
	}{
		{"unset falls back to default", nil, utils.DefaultMqttConnectTimeout},
		{"zero falls back to default", intPtr(0), utils.DefaultMqttConnectTimeout},
		{"negative falls back to default", intPtr(-5), utils.DefaultMqttConnectTimeout},
		{"positive override honored", intPtr(45), 45 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Device{MqttConnectTimeoutSeconds: tt.value}
			if got := d.MqttConnectTimeout(); got != tt.expect {
				t.Errorf("MqttConnectTimeout() = %v, want %v", got, tt.expect)
			}
		})
	}
}

// A worker count from any source is clamped to MaxWorkerCount: every worker is
// a goroutine started before the agent connects (sc-129688).
func TestResolvedWorkerCount_IsClampedToTheMaximum(t *testing.T) {
	huge := 50_000_000
	if got := (Device{WorkerCount: &huge}).ResolvedWorkerCount(); got != MaxWorkerCount {
		t.Errorf("ResolvedWorkerCount() = %d, want %d", got, MaxWorkerCount)
	}
	exact := MaxWorkerCount
	if got := (Device{WorkerCount: &exact}).ResolvedWorkerCount(); got != MaxWorkerCount {
		t.Errorf("ResolvedWorkerCount() = %d at the maximum", got)
	}
}

// Every Device field whose JSON name says it is a credential is listed in
// SecretConfigKeys and masked by Redacted; every listed key is a real field.
// A credential field added without either is caught here, not in a bundle.
func TestSecretConfigKeys_CoverEveryCredentialField(t *testing.T) {
	credential := regexp.MustCompile(`(?i)secret|token|password|credential|_key$|^key$`)
	listed := map[string]bool{}
	for _, k := range SecretConfigKeys {
		listed[k] = true
	}
	fields := map[string]reflect.StructField{}
	var filled Device
	v := reflect.ValueOf(&filled).Elem()
	for i := 0; i < v.NumField(); i++ {
		f := v.Type().Field(i)
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		if name == "" || name == "-" {
			continue
		}
		fields[name] = f
		if f.Type.Kind() == reflect.String {
			v.Field(i).SetString("value-of-" + name)
		}
	}
	for name, f := range fields {
		// A credential is a string; sas_token_lifetime_hours is an int.
		if f.Type.Kind() == reflect.String && credential.MatchString(name) && !listed[name] {
			t.Errorf("%s (%s) looks like a credential and is not in SecretConfigKeys", name, f.Name)
		}
	}
	for k := range listed {
		if _, ok := fields[k]; !ok {
			t.Errorf("SecretConfigKeys lists %q, which is not a Device field", k)
		}
	}
	// The URLs whose user:password@ Redacted masks (sc-129691, sc-139471).
	urlField := map[string]bool{"proxy_url": true, "mqtt_broker_url": true}
	redacted := reflect.ValueOf(filled.Redacted())
	for i := 0; i < redacted.NumField(); i++ {
		f := redacted.Type().Field(i)
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		if f.Type.Kind() != reflect.String {
			continue
		}
		got := redacted.Field(i).String()
		switch {
		case listed[name] && got != RedactedValue:
			t.Errorf("Redacted leaves %s as %q", name, got)
		case urlField[name] && got != "[unparseable proxy URL withheld]":
			t.Errorf("Redacted leaves %s as %q", name, got)
		case !listed[name] && !urlField[name] && got != "value-of-"+name:
			t.Errorf("Redacted changed %s to %q", name, got)
		}
	}
	// The receiver is a copy.
	if filled.SharedAccessKey != "value-of-shared_access_key" {
		t.Error("Redacted modified the receiver")
	}
	if (Device{}).Redacted().SharedAccessKey != "" {
		t.Error("an unset credential was replaced")
	}
	if got := (Device{ProxyURL: "http://user:pw@proxy:3128"}).Redacted().ProxyURL; got != "http://user:xxxxx@proxy:3128" {
		t.Errorf("proxy_url %q", got)
	}
}

func TestReleaseChannel(t *testing.T) {
	if got := (Device{}).ResolvedReleaseChannel(); got != ReleaseChannelStable {
		t.Errorf("empty resolves to %q, want stable", got)
	}
	if got := (Device{ReleaseChannel: ReleaseChannelBeta}).ResolvedReleaseChannel(); got != ReleaseChannelBeta {
		t.Errorf("beta resolves to %q", got)
	}
	for _, ok := range []string{ReleaseChannelStable, ReleaseChannelBeta} {
		if err := ValidateReleaseChannel(ok); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "Beta", "nightly", "stable "} {
		if err := ValidateReleaseChannel(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
