package main

import (
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"server/dbc"
)

const (
	DefaultHost             = "0.0.0.0"
	DefaultIngressPort      = 6100
	DefaultObserverPort     = 5400
	DefaultVideoIngressPort = 6200
	DefaultClientPort       = 6900 // client WebSocket for clients (the /v2 path)
	DefaultCFPort           = 6901 // the same handler behind Cloudflare Access
	DefaultDataDir          = "./data"
	DefaultInfluxURL        = "http://127.0.0.1:8181"
	DefaultInfluxDB         = "photon_dev"
	// DefaultInfluxQueries is how many history queries run at once across all
	// clients. 4 to 8 keeps InfluxDB busy without piling up work.
	DefaultInfluxQueries = 6
	// DefaultInfluxFlush is how long the DB writer holds rows before sending them.
	// Together with InfluxDB's own --wal-flush-interval (run it at 250ms too),
	// rows are queryable within about 500 ms of arriving. At 1 MiB/s of CAN a
	// 250 ms batch is still large enough to post efficiently.
	DefaultInfluxFlush = 250 * time.Millisecond

	// Ingest pool inputs; batch_pool.go derives the pool from them.
	// DefaultIngestRate is the upper bound from dbc/spec/topology.yaml: 8 buses,
	// 4.5 Mbit/s total; an 8-byte classic frame is ~111 bits, so ~40k frames/s
	// at 100% bus load, x 29 B per CANP v3 record.
	DefaultIngestRate = 40_000 * canpFrameSize
	// DefaultIngestLatency is half the car's own 20 ms batching (FLUSH_INTERVAL_US).
	DefaultIngestLatency = 10 * time.Millisecond
	// DefaultIngestStall is a choice: how long the decoder may stall (disk
	// append, GC) before readers stop and TCP pushes back on the car. At 10 ms
	// latency it gives 300 buffers of 16 KiB, about 4.7 MiB.
	DefaultIngestStall = 3 * time.Second

	// DefaultMemLimit is the Go heap's soft limit (debug.SetMemoryLimit), sized
	// for a server with about 1 GB of RAM: photon-server needs 50 to 70 MB.
	DefaultMemLimit = 96 << 20
	// MinMemLimit is the smallest limit that is not 0 (off).
	MinMemLimit = 16 << 20
	// DefaultLiveSeconds is how far back the live ring reaches. It covers
	// InfluxDB's ~0.5 s write delay, so a client that joins live loses no frames
	// to that delay, plus slack for a client that reads slowly. A choice: a
	// longer window costs memory, a shorter one gives gaps sooner.
	DefaultLiveSeconds = 5 * time.Second
)

// DefaultStoreMaxGB is how many GiB may be on disk under segments/ before appends
// wait. A choice: the old fixed limit was 8 GiB, and 64 leaves room for a longer
// recording.
const DefaultStoreMaxGB = 64

// DefaultArchive is whether sealed chunks are compressed in the background.
const DefaultArchive = true

// DefaultRclone is the rclone program the archiver runs.
const DefaultRclone = "rclone"

// Config holds runtime configuration for the photon server.
type Config struct {
	Host             string
	IngressPort      int
	ObserverPort     int
	VideoIngressPort int
	ClientPort       int    // client WebSocket port on the LAN (clients connect to /v2); 0 = off
	CFPort           int    // client WebSocket port behind Cloudflare Access, 127.0.0.1 only; 0 = off
	CFTeam           string // Cloudflare Access team name
	CFAud            string // Cloudflare Access application AUD tag
	WebDir           string // static web bundle served at /; empty = none
	DataDir          string
	StoreMaxGB       int // GiB on disk under segments/ before appends wait, at least 1
	Password         string
	IngressToken     string // optional car ingress auth token (env PHOTON_INGRESS_TOKEN only)
	InfluxURL        string // InfluxDB 3 base URL for decoded rows, or "off"
	InfluxDB         string
	InfluxToken      string        // env only, so it stays out of process listings
	InfluxFlush      time.Duration // send buffered rows this long after the first; 0 sends each Write at once
	InfluxNoSync     bool          // ask InfluxDB to acknowledge before its WAL is saved (no_sync=true)
	TrustCFIP        bool          // count loopback clients by CF-Connecting-IP (only when cloudflared is the one loopback client)
	InfluxQueries    int           // history queries to InfluxDB in flight at once, 1 to 64
	CAN              CANConfig
	Ingest           poolSizing    // sizes the ingest buffer pool
	MemLimit         int64         // Go heap soft limit in bytes (debug.SetMemoryLimit); 0 = off
	LiveSeconds      time.Duration // how far back the live ring for clients reaches
	Archive          bool          // compress sealed chunks to .segz files in the background
	ArchiveRemote    string        // rclone destination for the .segz files, e.g. sharepoint:photon/segments; empty = no upload
	Rclone           string        // the rclone program used for uploads
}

// CANConfig is how the server decodes the car's CAN frames. It is set here, not
// by flags; Photon web will edit it later.
type CANConfig struct {
	Decode      bool             // decode ingested frames with the DBCs
	DBCDir      string           // folder of *.dbc files, one per bus, named after the bus
	SampleRates []dbc.SampleRate // how fast the sensors behind multi-sample messages sample
}

// DefaultCANConfig is the car's CAN setup: the spec copied from the firmware
// repo, and the sample rates of its DAqCAN sensors.
func DefaultCANConfig() CANConfig {
	return CANConfig{
		Decode: false,
		// HighNoon 2026, the car running now. HighNoon 2027: dbc/spec/dbc or dbc/spec-cdr/dbc.
		DBCDir: "dbc/highnoon2026",
		SampleRates: []dbc.SampleRate{
			{Messages: `Chassis(Acceleration|Gyro)Data`, Hz: 208},
			{Messages: `Upright\w+(Acceleration|Gyro)Data`, Hz: 416},
			{Messages: `Upright\w+WheelSpeedData`, Hz: 100},
			{Messages: `Suspension\w+Data`, Hz: 500},
		},
	}
}

// IngressAddr returns the TCP listen address for the ingress service.
func (c *Config) IngressAddr() string {
	return net.JoinHostPort(c.Host, strconv.Itoa(c.IngressPort))
}

// ObserverAddr returns the TCP listen address for the observer status service.
func (c *Config) ObserverAddr() string {
	return net.JoinHostPort(c.Host, strconv.Itoa(c.ObserverPort))
}

// VideoIngressAddr returns the UDP+TCP listen address for RTP/H.264 ingress.
func (c *Config) VideoIngressAddr() string {
	return net.JoinHostPort(c.Host, strconv.Itoa(c.VideoIngressPort))
}

// VideoRTCPAddr returns the UDP listen address for RTCP sender reports.
//
// RTCP conventionally sits on the RTP port plus one (RFC 3550 §11), so it is
// derived rather than configured: a separate flag would let the two drift apart
// and every sender already assumes the convention.
func (c *Config) VideoRTCPAddr() string {
	return net.JoinHostPort(c.Host, strconv.Itoa(c.VideoIngressPort+1))
}

// SegmentsDir returns the path where log segments are stored.
func (c *Config) SegmentsDir() string {
	return filepath.Join(c.DataDir, "segments")
}

// VideoSegmentsDir returns the path where compressed video segments are stored.
func (c *Config) VideoSegmentsDir() string {
	return filepath.Join(c.DataDir, "video", "segments")
}

// Validate checks that the configuration values are valid.
func (c *Config) Validate() error {
	ports := []struct {
		name string
		port int
	}{
		{"ingress", c.IngressPort},
		{"observer", c.ObserverPort},
		{"video-ingress", c.VideoIngressPort},
	}
	if c.ClientPort != 0 {
		ports = append(ports, struct {
			name string
			port int
		}{"client", c.ClientPort})
	}
	if c.CFPort != 0 {
		ports = append(ports, struct {
			name string
			port int
		}{"cf", c.CFPort})
	}
	for _, p := range ports {
		if p.port < 1 || p.port > 65535 {
			return fmt.Errorf("invalid %s port: %d (must be between 1 and 65535)", p.name, p.port)
		}
	}
	for i := 0; i < len(ports); i++ {
		for j := i + 1; j < len(ports); j++ {
			if ports[i].port == ports[j].port {
				return fmt.Errorf("%s port (%d) and %s port (%d) must not be identical",
					ports[i].name, ports[i].port, ports[j].name, ports[j].port)
			}
		}
	}
	if strings.TrimSpace(c.DataDir) == "" {
		return fmt.Errorf("data directory cannot be empty")
	}
	if c.StoreMaxGB < 1 {
		return fmt.Errorf("invalid store max: %d GiB (must be at least 1)", c.StoreMaxGB)
	}
	if c.InfluxFlush < 0 {
		return fmt.Errorf("invalid influx flush interval: %s (must not be negative)", c.InfluxFlush)
	}
	if c.InfluxQueries < 1 || c.InfluxQueries > 64 {
		return fmt.Errorf("invalid influx queries: %d (must be between 1 and 64)", c.InfluxQueries)
	}
	if c.Ingest.Rate <= 0 || c.Ingest.Latency <= 0 || c.Ingest.Stall < c.Ingest.Latency {
		return fmt.Errorf("invalid ingest pool: rate %d B/s, latency %s, stall %s (need rate and latency above zero, stall at least latency)",
			c.Ingest.Rate, c.Ingest.Latency, c.Ingest.Stall)
	}
	if c.LiveSeconds <= 0 {
		return fmt.Errorf("invalid live window: %s (must be above zero)", c.LiveSeconds)
	}
	if c.MemLimit < 0 || (c.MemLimit > 0 && c.MemLimit < MinMemLimit) {
		return fmt.Errorf("invalid mem limit: %d bytes (must be 0 for off, or at least %d)", c.MemLimit, MinMemLimit)
	}
	if c.CAN.Decode && strings.TrimSpace(c.CAN.DBCDir) == "" {
		return fmt.Errorf("CAN decoding is on but no DBC directory is set")
	}
	return nil
}

// ParseConfig builds a Config from CLI arguments and environment variables.
func ParseConfig(args []string) (*Config, error) {
	return ParseConfigWithEnv(os.Getenv, args, os.Stderr)
}

// ParseConfigWithEnv parses configuration with custom environment lookup and output writer.
func ParseConfigWithEnv(getenv func(string) string, args []string, output io.Writer) (*Config, error) {
	cfg := &Config{
		Host:             DefaultHost,
		IngressPort:      DefaultIngressPort,
		ObserverPort:     DefaultObserverPort,
		VideoIngressPort: DefaultVideoIngressPort,
		ClientPort:       DefaultClientPort,
		CFPort:           DefaultCFPort,
		DataDir:          DefaultDataDir,
		StoreMaxGB:       DefaultStoreMaxGB,
		InfluxURL:        DefaultInfluxURL,
		InfluxDB:         DefaultInfluxDB,
		InfluxFlush:      DefaultInfluxFlush,
		InfluxQueries:    DefaultInfluxQueries,
		CAN:              DefaultCANConfig(),
		Ingest:           poolSizing{Rate: DefaultIngestRate, Latency: DefaultIngestLatency, Stall: DefaultIngestStall},
		MemLimit:         DefaultMemLimit,
		LiveSeconds:      DefaultLiveSeconds,
		Archive:          DefaultArchive,
		Rclone:           DefaultRclone,
	}

	// Environment variable fallbacks
	if host := getenvFirst(getenv, "PHOTON_HOST", "PHOTON_BIND", "PHOTON_BIND_ADDR"); host != "" {
		cfg.Host = host
	}
	if tok := strings.TrimSpace(getenv("PHOTON_INGRESS_TOKEN")); tok != "" {
		cfg.IngressToken = tok
	}
	if portStr := getenvFirst(getenv, "PHOTON_INGRESS_PORT"); portStr != "" {
		if p, err := strconv.Atoi(portStr); err == nil {
			cfg.IngressPort = p
		}
	}
	if portStr := getenvFirst(getenv, "PHOTON_OBSERVER_PORT"); portStr != "" {
		if p, err := strconv.Atoi(portStr); err == nil {
			cfg.ObserverPort = p
		}
	}
	if dir := getenvFirst(getenv, "PHOTON_STORAGE_PATH", "PHOTON_DATA_DIR"); dir != "" {
		cfg.DataDir = dir
	}
	if v := getenvFirst(getenv, "PHOTON_STORE_MAX_GB"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("PHOTON_STORE_MAX_GB: %w", err)
		}
		cfg.StoreMaxGB = n
	}
	if portStr := getenvFirst(getenv, "PHOTON_VIDEO_INGRESS_PORT"); portStr != "" {
		if p, err := strconv.Atoi(portStr); err == nil {
			cfg.VideoIngressPort = p
		}
	}
	// PHOTON_V2_PORT and PHOTON_V2_CF_PORT are the names before the v2 prefix was dropped.
	if portStr := getenvFirst(getenv, "PHOTON_CLIENT_PORT", "PHOTON_V2_PORT"); portStr != "" {
		if p, err := strconv.Atoi(portStr); err == nil {
			cfg.ClientPort = p
		}
	}
	if portStr := getenvFirst(getenv, "PHOTON_CF_PORT", "PHOTON_V2_CF_PORT"); portStr != "" {
		if p, err := strconv.Atoi(portStr); err == nil {
			cfg.CFPort = p
		}
	}
	if v := getenvFirst(getenv, "PHOTON_CF_TEAM"); v != "" {
		cfg.CFTeam = v
	}
	if v := getenvFirst(getenv, "PHOTON_CF_AUD"); v != "" {
		cfg.CFAud = v
	}
	if v := getenvFirst(getenv, "PHOTON_WEB_DIR"); v != "" {
		cfg.WebDir = v
	}
	if dir := getenvFirst(getenv, "PHOTON_DBC_DIR"); dir != "" {
		cfg.CAN.DBCDir = dir
	}
	if secret := getenvFirst(getenv, "PHOTON_PASSWORD"); secret != "" {
		cfg.Password = secret
	}
	if u := getenvFirst(getenv, "PHOTON_INFLUX_URL"); u != "" {
		cfg.InfluxURL = u
	}
	if db := getenvFirst(getenv, "PHOTON_INFLUX_DB"); db != "" {
		cfg.InfluxDB = db
	}
	if v := getenvFirst(getenv, "PHOTON_INFLUX_FLUSH"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.InfluxFlush = d
		}
	}
	if v := getenvFirst(getenv, "PHOTON_INFLUX_NO_SYNC"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.InfluxNoSync = b
		}
	}
	if v := getenvFirst(getenv, "PHOTON_TRUST_CF_IP"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.TrustCFIP = b
		}
	}
	if v := getenvFirst(getenv, "PHOTON_INFLUX_QUERIES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.InfluxQueries = n
		}
	}
	cfg.InfluxToken = getenvFirst(getenv, "PHOTON_INFLUX_TOKEN", "INFLUXDB3_AUTH_TOKEN")
	if v := getenvFirst(getenv, "PHOTON_INGEST_RATE"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Ingest.Rate = n
		}
	}
	if v := getenvFirst(getenv, "PHOTON_INGEST_LATENCY"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.Ingest.Latency = d
		}
	}
	if v := getenvFirst(getenv, "PHOTON_INGEST_STALL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.Ingest.Stall = d
		}
	}
	if v := getenvFirst(getenv, "PHOTON_LIVE_SECONDS"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.LiveSeconds = d
		}
	}
	if v := getenvFirst(getenv, "PHOTON_MEM_LIMIT"); v != "" {
		n, err := parseByteSize(v)
		if err != nil {
			return nil, fmt.Errorf("PHOTON_MEM_LIMIT: %w", err)
		}
		cfg.MemLimit = n
	}
	if v := getenvFirst(getenv, "PHOTON_ARCHIVE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("PHOTON_ARCHIVE: %w", err)
		}
		cfg.Archive = b
	}
	if v := getenvFirst(getenv, "PHOTON_ARCHIVE_REMOTE"); v != "" {
		cfg.ArchiveRemote = v
	}
	if v := getenvFirst(getenv, "PHOTON_RCLONE"); v != "" {
		cfg.Rclone = v
	}

	fs := flag.NewFlagSet("photon-server", flag.ContinueOnError)
	fs.SetOutput(output)

	var hostFlag string
	var ingressPortFlag int
	var observerPortFlag int
	var videoIngressPortFlag int
	var clientPortFlag, cfPortFlag int
	var cfTeamFlag, cfAudFlag, webDirFlag string
	var dataDirFlag string
	var storeMaxGBFlag int
	var dbcDirFlag string
	var passwordFlag string
	var influxURLFlag string
	var influxDBFlag string
	var influxFlushFlag time.Duration
	var influxNoSyncFlag bool
	var trustCFIPFlag bool
	var influxQueriesFlag int
	var ingestRateFlag int
	var ingestLatencyFlag, ingestStallFlag time.Duration
	var liveSecondsFlag time.Duration
	memLimitFlag := byteSizeFlag(cfg.MemLimit)
	var archiveFlag bool
	var archiveRemoteFlag, rcloneFlag string

	fs.StringVar(&hostFlag, "host", cfg.Host, "Bind host/IP address (e.g. 0.0.0.0 for all interfaces, 127.0.0.1 for local only)")
	fs.StringVar(&hostFlag, "bind", cfg.Host, "Alias for -host")
	fs.IntVar(&ingressPortFlag, "ingress-port", cfg.IngressPort, "TCP port for CANP ingress stream")
	fs.IntVar(&ingressPortFlag, "ingress", cfg.IngressPort, "Alias for -ingress-port")
	fs.IntVar(&observerPortFlag, "observer-port", cfg.ObserverPort, "TCP port for observer JSON telemetry")
	fs.IntVar(&observerPortFlag, "observer", cfg.ObserverPort, "Alias for -observer-port")
	fs.IntVar(&videoIngressPortFlag, "video-ingress-port", cfg.VideoIngressPort, "UDP+TCP port for RTP/H.264 video ingress")
	fs.IntVar(&videoIngressPortFlag, "video-ingress", cfg.VideoIngressPort, "Alias for -video-ingress-port")
	fs.IntVar(&clientPortFlag, "client-port", cfg.ClientPort, "WebSocket port for clients on the LAN (/v2); 0 = off (env PHOTON_CLIENT_PORT)")
	fs.IntVar(&clientPortFlag, "v2-port", cfg.ClientPort, "Deprecated alias for -client-port")
	fs.IntVar(&cfPortFlag, "cf-port", cfg.CFPort, "WebSocket port behind Cloudflare Access, 127.0.0.1; 0 = off (env PHOTON_CF_PORT)")
	fs.IntVar(&cfPortFlag, "v2-cf-port", cfg.CFPort, "Deprecated alias for -cf-port")
	fs.StringVar(&cfTeamFlag, "cf-team", cfg.CFTeam, "Cloudflare Access team name (issuer https://<team>.cloudflareaccess.com)")
	fs.StringVar(&cfAudFlag, "cf-aud", cfg.CFAud, "Cloudflare Access application AUD tag")
	fs.StringVar(&webDirFlag, "web-dir", cfg.WebDir, "static web bundle served at / (empty = none)")
	fs.StringVar(&dataDirFlag, "data-dir", cfg.DataDir, "Directory path for persistent storage segments")
	fs.StringVar(&dataDirFlag, "storage-path", cfg.DataDir, "Alias for -data-dir")
	fs.IntVar(&storeMaxGBFlag, "store-max-gb", cfg.StoreMaxGB, "GiB on disk under segments/ before appends wait, at least 1 (env PHOTON_STORE_MAX_GB)")
	fs.StringVar(&dbcDirFlag, "dbc-dir", cfg.CAN.DBCDir, "folder of *.dbc files the CAN decoder uses, one per bus: dbc/highnoon2026 (HighNoon 2026), dbc/spec/dbc or dbc/spec-cdr/dbc (HighNoon 2027)")
	fs.StringVar(&passwordFlag, "password", cfg.Password, "shared client password (env: PHOTON_PASSWORD)")
	fs.StringVar(&influxURLFlag, "influx-url", cfg.InfluxURL, "InfluxDB 3 URL for decoded rows, or 'off'")
	fs.StringVar(&influxDBFlag, "influx-db", cfg.InfluxDB, "InfluxDB database for decoded rows")
	fs.DurationVar(&influxFlushFlag, "influx-flush", cfg.InfluxFlush, "send buffered rows to InfluxDB this long after the first one (0 = each batch at once)")
	fs.BoolVar(&trustCFIPFlag, "trust-cf-ip", cfg.TrustCFIP, "count clients from loopback by their CF-Connecting-IP header, for the login cooldown; set only when cloudflared is the one loopback client (env PHOTON_TRUST_CF_IP)")
	fs.BoolVar(&influxNoSyncFlag, "influx-no-sync", cfg.InfluxNoSync, "InfluxDB acknowledges before its WAL is saved (faster ack, may lose the last WAL interval on crash, hides some write errors)")
	fs.IntVar(&influxQueriesFlag, "influx-queries", cfg.InfluxQueries, "history queries to InfluxDB in flight at once, 1 to 64 (env PHOTON_INFLUX_QUERIES)")
	fs.IntVar(&ingestRateFlag, "ingest-rate", cfg.Ingest.Rate, "peak CAN ingest in bytes/s; sizes the ingest pool")
	fs.DurationVar(&ingestLatencyFlag, "ingest-latency", cfg.Ingest.Latency, "hand a buffer to the decoder at most this long after its first batch")
	fs.DurationVar(&ingestStallFlag, "ingest-stall", cfg.Ingest.Stall, "decoder stall the ingest pool absorbs before TCP pushes back")
	fs.DurationVar(&liveSecondsFlag, "live-seconds", cfg.LiveSeconds, "how far back the live ring for clients reaches; a client that falls further behind gets a gap")
	fs.Var(&memLimitFlag, "mem-limit", "Go heap soft limit, e.g. 96MiB; 0 = off (env PHOTON_MEM_LIMIT)")
	fs.BoolVar(&archiveFlag, "archive", cfg.Archive, "compress sealed chunks to .segz files in the background (env PHOTON_ARCHIVE)")
	fs.StringVar(&archiveRemoteFlag, "archive-remote", cfg.ArchiveRemote, "rclone destination for the compressed chunks, e.g. sharepoint:photon/segments; empty = no upload (env PHOTON_ARCHIVE_REMOTE)")
	fs.StringVar(&rcloneFlag, "rclone", cfg.Rclone, "rclone program used to upload compressed chunks (env PHOTON_RCLONE)")

	fs.Usage = func() {
		fmt.Fprintf(output, "Usage of photon-server:\n")
		fmt.Fprintf(output, "  photon-server [flags]\n\n")
		fmt.Fprintf(output, "Flags:\n")
		fmt.Fprintf(output, "  -host, -bind string          Bind host/IP address (default %q, env: PHOTON_HOST)\n", DefaultHost)
		fmt.Fprintf(output, "  -ingress-port, -ingress int  TCP ingress port (default %d, env: PHOTON_INGRESS_PORT)\n", DefaultIngressPort)
		fmt.Fprintf(output, "  -observer-port, -observer int TCP observer port (default %d, env: PHOTON_OBSERVER_PORT)\n", DefaultObserverPort)
		fmt.Fprintf(output, "  -video-ingress-port, -video-ingress int UDP+TCP RTP/H.264 ingress port (default %d, env: PHOTON_VIDEO_INGRESS_PORT)\n", DefaultVideoIngressPort)
		fmt.Fprintf(output, "  -client-port int             WebSocket port for clients on the LAN, /v2 (default %d, env: PHOTON_CLIENT_PORT; 0 = off)\n", DefaultClientPort)
		fmt.Fprintf(output, "  -cf-port int                 WebSocket port behind Cloudflare Access, 127.0.0.1 (default %d, env: PHOTON_CF_PORT; 0 = off)\n", DefaultCFPort)
		fmt.Fprintf(output, "  -v2-port, -v2-cf-port int    deprecated aliases for -client-port and -cf-port (env PHOTON_V2_PORT, PHOTON_V2_CF_PORT)\n")
		fmt.Fprintf(output, "  -cf-team string              Cloudflare Access team name (env: PHOTON_CF_TEAM)\n")
		fmt.Fprintf(output, "  -cf-aud string               Cloudflare Access application AUD tag (env: PHOTON_CF_AUD)\n")
		fmt.Fprintf(output, "  -web-dir string              static web bundle served at / (env: PHOTON_WEB_DIR; empty = none)\n")
		fmt.Fprintf(output, "  -data-dir, -storage-path string Storage directory (default %q, env: PHOTON_DATA_DIR)\n", DefaultDataDir)
		fmt.Fprintf(output, "  -store-max-gb int            GiB on disk under segments/ before appends wait (default %d, env: PHOTON_STORE_MAX_GB)\n", DefaultStoreMaxGB)
		fmt.Fprintf(output, "  -dbc-dir string              DBC folder for the CAN decoder (default %q, env: PHOTON_DBC_DIR;\n", DefaultCANConfig().DBCDir)
		fmt.Fprintf(output, "                               HighNoon 2027: dbc/spec/dbc, or dbc/spec-cdr/dbc for the newer CAN/cdr spec)\n")
		fmt.Fprintf(output, "  -password string             client password (env: PHOTON_PASSWORD; random if unset)\n")
		fmt.Fprintf(output, "  -influx-url string           InfluxDB 3 URL for decoded rows, or off (default %q, env: PHOTON_INFLUX_URL)\n", DefaultInfluxURL)
		fmt.Fprintf(output, "  -influx-db string            InfluxDB database (default %q, env: PHOTON_INFLUX_DB)\n", DefaultInfluxDB)
		fmt.Fprintf(output, "  -influx-queries int          history queries in flight at once, 1 to 64 (default %d, env: PHOTON_INFLUX_QUERIES)\n", DefaultInfluxQueries)
		fmt.Fprintf(output, "                               token: env PHOTON_INFLUX_TOKEN or INFLUXDB3_AUTH_TOKEN\n")
		fmt.Fprintf(output, "  -ingest-rate int             peak CAN bytes/s for pool sizing (default %d, env: PHOTON_INGEST_RATE)\n", DefaultIngestRate)
		fmt.Fprintf(output, "  -ingest-latency duration     max wait before a buffer goes to the decoder (default %s, env: PHOTON_INGEST_LATENCY)\n", DefaultIngestLatency)
		fmt.Fprintf(output, "  -ingest-stall duration       decoder stall the pool absorbs (default %s, env: PHOTON_INGEST_STALL)\n", DefaultIngestStall)
		fmt.Fprintf(output, "  -live-seconds duration       live ring window for clients (default %s, env: PHOTON_LIVE_SECONDS)\n", DefaultLiveSeconds)
		fmt.Fprintf(output, "  -mem-limit size              Go heap soft limit, e.g. 96MiB; 0 = off (default 96MiB, env: PHOTON_MEM_LIMIT)\n")
		fmt.Fprintf(output, "  -archive                     compress sealed chunks to .segz in the background (default %t, env: PHOTON_ARCHIVE)\n", true)
		fmt.Fprintf(output, "  -archive-remote string       rclone destination for compressed chunks, empty = no upload (env: PHOTON_ARCHIVE_REMOTE)\n")
		fmt.Fprintf(output, "  -rclone string               rclone program for uploads (default %q, env: PHOTON_RCLONE)\n", DefaultRclone)
	}

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	cfg.Host = hostFlag
	cfg.IngressPort = ingressPortFlag
	cfg.ObserverPort = observerPortFlag
	cfg.VideoIngressPort = videoIngressPortFlag
	cfg.ClientPort = clientPortFlag
	cfg.CFPort = cfPortFlag
	cfg.CFTeam = cfTeamFlag
	cfg.CFAud = cfAudFlag
	cfg.WebDir = webDirFlag
	cfg.DataDir = dataDirFlag
	cfg.StoreMaxGB = storeMaxGBFlag
	cfg.CAN.DBCDir = dbcDirFlag
	cfg.Password = passwordFlag
	cfg.InfluxURL = influxURLFlag
	cfg.InfluxDB = influxDBFlag
	cfg.InfluxFlush = influxFlushFlag
	cfg.InfluxNoSync = influxNoSyncFlag
	cfg.TrustCFIP = trustCFIPFlag
	cfg.InfluxQueries = influxQueriesFlag
	cfg.Ingest = poolSizing{Rate: ingestRateFlag, Latency: ingestLatencyFlag, Stall: ingestStallFlag}
	cfg.LiveSeconds = liveSecondsFlag
	cfg.MemLimit = int64(memLimitFlag)
	cfg.Archive = archiveFlag
	cfg.ArchiveRemote = archiveRemoteFlag
	cfg.Rclone = rcloneFlag

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

// byteSizeFlag is a flag whose value is a size such as 96MiB, held in bytes.
type byteSizeFlag int64

func (b *byteSizeFlag) String() string {
	if b == nil {
		return "0"
	}
	return strconv.FormatInt(int64(*b), 10)
}

func (b *byteSizeFlag) Set(v string) error {
	n, err := parseByteSize(v)
	if err != nil {
		return err
	}
	*b = byteSizeFlag(n)
	return nil
}

// parseByteSize reads a size of bytes: a plain number, or one with a suffix of
// B, K, KiB, M, MiB, G or GiB. The units are binary, so 1 MiB is 1<<20 bytes.
func parseByteSize(s string) (int64, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	units := []struct {
		suffix string
		mult   int64
	}{
		{"gib", 1 << 30}, {"mib", 1 << 20}, {"kib", 1 << 10},
		{"g", 1 << 30}, {"m", 1 << 20}, {"k", 1 << 10}, {"b", 1},
	}
	mult := int64(1)
	for _, u := range units {
		if strings.HasSuffix(t, u.suffix) {
			t, mult = strings.TrimSpace(strings.TrimSuffix(t, u.suffix)), u.mult
			break
		}
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt64/mult {
		return 0, fmt.Errorf("%q is not a size like 96MiB, or 0 for off", s)
	}
	return n * mult, nil
}

func getenvFirst(getenv func(string) string, keys ...string) string {
	for _, key := range keys {
		if val := strings.TrimSpace(getenv(key)); val != "" {
			return val
		}
	}
	return ""
}
