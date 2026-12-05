package main

import (
	"bytes"
	"path/filepath"
	"testing"
)

func TestDefaultConfig(t *testing.T) {
	emptyEnv := func(string) string { return "" }
	var buf bytes.Buffer
	cfg, err := ParseConfigWithEnv(emptyEnv, []string{}, &buf)
	if err != nil {
		t.Fatalf("unexpected error parsing default config: %v", err)
	}

	if cfg.Host != DefaultHost {
		t.Errorf("expected host %q, got %q", DefaultHost, cfg.Host)
	}
	if cfg.IngressPort != DefaultIngressPort {
		t.Errorf("expected ingress port %d, got %d", DefaultIngressPort, cfg.IngressPort)
	}
	if cfg.ClientPort != DefaultClientPort {
		t.Errorf("expected client port %d, got %d", DefaultClientPort, cfg.ClientPort)
	}
	if cfg.CFPort != DefaultCFPort {
		t.Errorf("expected cf port %d, got %d", DefaultCFPort, cfg.CFPort)
	}
	if cfg.ObserverPort != DefaultObserverPort {
		t.Errorf("expected observer port %d, got %d", DefaultObserverPort, cfg.ObserverPort)
	}
	if cfg.VideoIngressPort != DefaultVideoIngressPort {
		t.Errorf("expected video ingress port %d, got %d", DefaultVideoIngressPort, cfg.VideoIngressPort)
	}
	if cfg.DataDir != DefaultDataDir {
		t.Errorf("expected data dir %q, got %q", DefaultDataDir, cfg.DataDir)
	}
	if got := cfg.SegmentsDir(); got != filepath.Join(DefaultDataDir, "segments") {
		t.Errorf("expected segments dir %q, got %q", filepath.Join(DefaultDataDir, "segments"), got)
	}
	if got := cfg.VideoSegmentsDir(); got != filepath.Join(DefaultDataDir, "video", "segments") {
		t.Errorf("expected video segments dir %q, got %q", filepath.Join(DefaultDataDir, "video", "segments"), got)
	}
	if cfg.CAN.DBCDir != DefaultCANConfig().DBCDir {
		t.Errorf("expected DBC dir %q, got %q", DefaultCANConfig().DBCDir, cfg.CAN.DBCDir)
	}
}

func TestRetiredFlagsAreGone(t *testing.T) {
	emptyEnv := func(string) string { return "" }
	for _, args := range [][]string{
		{"-ui", "off"},
		{"-live-writer", "off"},
		{"-dbc", "x.dbc"},
		{"-tsdb-dir", "x"},
		{"-video-client-port", "6700"},
		{"-video-udp-port", "6800"},
	} {
		var buf bytes.Buffer
		if _, err := ParseConfigWithEnv(emptyEnv, args, &buf); err == nil {
			t.Errorf("expected %v to be rejected as an unknown flag", args)
		}
	}
}

func TestEnvFallback(t *testing.T) {
	mockEnv := map[string]string{
		"PHOTON_HOST":               "127.0.0.1",
		"PHOTON_INGRESS_PORT":       "7100",
		"PHOTON_CLIENT_PORT":        "7500",
		"PHOTON_CF_PORT":            "7501",
		"PHOTON_OBSERVER_PORT":      "7400",
		"PHOTON_VIDEO_INGRESS_PORT": "7600",
		"PHOTON_DATA_DIR":           "/custom/data",
	}
	lookupEnv := func(k string) string { return mockEnv[k] }

	var buf bytes.Buffer
	cfg, err := ParseConfigWithEnv(lookupEnv, []string{}, &buf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Host != "127.0.0.1" {
		t.Errorf("expected host 127.0.0.1, got %q", cfg.Host)
	}
	if cfg.IngressPort != 7100 {
		t.Errorf("expected ingress port 7100, got %d", cfg.IngressPort)
	}
	if cfg.ClientPort != 7500 {
		t.Errorf("expected client port 7500, got %d", cfg.ClientPort)
	}
	if cfg.CFPort != 7501 {
		t.Errorf("expected cf port 7501, got %d", cfg.CFPort)
	}
	if cfg.ObserverPort != 7400 {
		t.Errorf("expected observer port 7400, got %d", cfg.ObserverPort)
	}
	if cfg.VideoIngressPort != 7600 {
		t.Errorf("expected video ingress port 7600, got %d", cfg.VideoIngressPort)
	}
	if cfg.DataDir != "/custom/data" {
		t.Errorf("expected data dir /custom/data, got %q", cfg.DataDir)
	}
}

func TestDeprecatedV2EnvAndFlagsStillWork(t *testing.T) {
	mockEnv := map[string]string{
		"PHOTON_V2_PORT":    "7900",
		"PHOTON_V2_CF_PORT": "7901",
	}
	var buf bytes.Buffer
	cfg, err := ParseConfigWithEnv(func(k string) string { return mockEnv[k] }, []string{}, &buf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.ClientPort != 7900 || cfg.CFPort != 7901 {
		t.Errorf("PHOTON_V2_PORT/PHOTON_V2_CF_PORT: got client %d cf %d", cfg.ClientPort, cfg.CFPort)
	}

	cfg, err = ParseConfigWithEnv(func(string) string { return "" }, []string{"-v2-port", "7800", "-v2-cf-port", "7801"}, &buf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.ClientPort != 7800 || cfg.CFPort != 7801 {
		t.Errorf("-v2-port/-v2-cf-port: got client %d cf %d", cfg.ClientPort, cfg.CFPort)
	}
}

func TestFlagOverridesEnv(t *testing.T) {
	mockEnv := map[string]string{
		"PHOTON_CLIENT_PORT": "8500",
		"PHOTON_CF_PORT":     "8501",
	}
	lookupEnv := func(k string) string { return mockEnv[k] }

	var buf bytes.Buffer
	cfg, err := ParseConfigWithEnv(lookupEnv, []string{
		"-client-port", "8600",
		"-cf-port", "8601",
		"-ingress-port", "8100",
	}, &buf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.ClientPort != 8600 {
		t.Errorf("expected flag to override env: client port 8600, got %d", cfg.ClientPort)
	}
	if cfg.CFPort != 8601 {
		t.Errorf("expected flag to override env: cf port 8601, got %d", cfg.CFPort)
	}
	if cfg.IngressPort != 8100 {
		t.Errorf("expected ingress port 8100, got %d", cfg.IngressPort)
	}
}

func TestFlagAliases(t *testing.T) {
	emptyEnv := func(string) string { return "" }
	var buf bytes.Buffer
	cfg, err := ParseConfigWithEnv(emptyEnv, []string{
		"-bind", "127.0.0.1",
		"-ingress", "6110",
		"-observer", "5401",
		"-video-ingress", "6210",
		"-storage-path", "/tmp/photon-data",
	}, &buf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Host != "127.0.0.1" {
		t.Errorf("expected host 127.0.0.1 from -bind, got %q", cfg.Host)
	}
	if cfg.IngressPort != 6110 {
		t.Errorf("expected ingress port 6110 from -ingress, got %d", cfg.IngressPort)
	}
	if cfg.ObserverPort != 5401 {
		t.Errorf("expected observer port 5401 from -observer, got %d", cfg.ObserverPort)
	}
	if cfg.VideoIngressPort != 6210 {
		t.Errorf("expected video ingress port 6210 from -video-ingress, got %d", cfg.VideoIngressPort)
	}
	if cfg.DataDir != "/tmp/photon-data" {
		t.Errorf("expected data dir from -storage-path, got %q", cfg.DataDir)
	}
}

func TestValidationErrors(t *testing.T) {
	base := func() Config {
		return Config{
			Host:             "0.0.0.0",
			IngressPort:      6100,
			ClientPort:       6900,
			CFPort:           6901,
			ObserverPort:     5400,
			VideoIngressPort: 6200,
			DataDir:          "./data",
			StoreMaxGB:       64,
			InfluxQueries:    6,
			Ingest:           poolSizing{Rate: DefaultIngestRate, Latency: DefaultIngestLatency, Stall: DefaultIngestStall},
			LiveSeconds:      DefaultLiveSeconds,
		}
	}
	if err := func() error { c := base(); return c.Validate() }(); err != nil {
		t.Fatalf("the base configuration should be valid: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{"invalid ingress port (0)", func(c *Config) { c.IngressPort = 0 }},
		{"invalid client port (>65535)", func(c *Config) { c.ClientPort = 70000 }},
		{"duplicate ingress and client ports", func(c *Config) { c.ClientPort = c.IngressPort }},
		{"duplicate video ingress and cf ports", func(c *Config) { c.CFPort = c.VideoIngressPort }},
		{"empty data dir", func(c *Config) { c.DataDir = "" }},
		{"store max below 1 GiB", func(c *Config) { c.StoreMaxGB = 0 }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := base()
			tt.mutate(&c)
			if err := c.Validate(); err == nil {
				t.Errorf("expected validation error for %s, got nil", tt.name)
			}
		})
	}
}
