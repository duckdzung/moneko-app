package main

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/duckdzung/moneko-app/backend/internal/adapters/httpapi"
)

// Runtime selects which startup rules apply. Unset means the original host
// behaviour: the listener and the optional telemetry Collector stay on a
// numeric loopback address.
type runtime string

const (
	runtimeHost      runtime = "host"
	runtimeContainer runtime = "container"

	// envRuntime is read separately so that "set" and "unset" differ.
	envRuntime = "MONEKO_RUNTIME"

	// containerOTLPEndpoint is the one telemetry endpoint a container may
	// export to besides numeric loopback: the Compose service named
	// "collector". It is a literal so no other hostname can be configured.
	containerOTLPEndpoint = "collector:4317"

	// containerWildcardIPv4 binds every interface of the container. It is
	// only accepted in the container runtime.
	containerWildcardIPv4 = "0.0.0.0"

	hintListenHost = "MONEKO_LISTEN_ADDR must be a numeric loopback host:port such as 127.0.0.1:18080"
	hintListenCont = "MONEKO_LISTEN_ADDR must be a numeric loopback host:port, 0.0.0.0:port or the container's own numeric address"
	hintOTLPHost   = "MONEKO_OTLP_ENDPOINT must be a numeric loopback host:port such as 127.0.0.1:14317, or unset to disable export"
	hintOTLPCont   = "MONEKO_OTLP_ENDPOINT must be a numeric loopback host:port or exactly collector:4317, or unset to disable export"
	// envDSNFile holds the database DSN in the container runtime.
	envDSNFile = "MONEKO_DB_DSN_FILE"

	// maxDSNFileBytes bounds the secret file; a larger file is refused.
	maxDSNFileBytes = 8 * 1024

	hintMode = "MONEKO_MODE must be demo (without MONEKO_PUBLIC_ORIGIN) or auth (with MONEKO_PUBLIC_ORIGIN)"
)

// config is the validated startup configuration. loadConfig returns a
// *stageError instead of a partially valid config.
type config struct {
	Runtime      runtime
	ListenAddr   string
	DBDSN        string
	Mode         string
	PublicOrigin string
	OTLPEndpoint string
}

// loadConfig reads and validates the environment. lookup is os.Getenv in
// production and a map in tests. Every rejection is a *stageError with a
// static hint; no value read from the environment is ever echoed.
func loadConfig(lookup func(string) string) (config, error) {
	cfg := config{
		ListenAddr:   envLookup(lookup, "MONEKO_LISTEN_ADDR", "127.0.0.1:18080"),
		DBDSN:        lookup("MONEKO_DB_DSN"),
		Mode:         envLookup(lookup, "MONEKO_MODE", "demo"),
		PublicOrigin: lookup("MONEKO_PUBLIC_ORIGIN"),
		OTLPEndpoint: lookup("MONEKO_OTLP_ENDPOINT"),
	}
	dsnFile := lookup(envDSNFile)
	switch lookup(envRuntime) {
	case "", string(runtimeHost):
		cfg.Runtime = runtimeHost
	case string(runtimeContainer):
		cfg.Runtime = runtimeContainer
	default:
		return config{}, configError("MONEKO_RUNTIME must be unset, host or container")
	}
	if cfg.Runtime == runtimeContainer {
		// Container is an explicit opt-in: no demo and no fallback to the host
		// default. MONEKO_MODE must be written out.
		if lookup("MONEKO_MODE") != "auth" {
			return config{}, configError("MONEKO_RUNTIME=container requires MONEKO_MODE=auth to be set explicitly; demo is not available in a container")
		}
		cfg.Mode = "auth"
		// The adapter's own rule, so an origin the router would refuse fails
		// before the database is opened or migrated.
		if !httpapi.ValidatePublicOrigin(cfg.PublicOrigin) {
			return config{}, configError("MONEKO_PUBLIC_ORIGIN must be a valid HTTPS origin such as https://app.example.com")
		}
	}
	if cfg.Runtime == runtimeContainer {
		// The DSN comes only from a secret file. The environment form is
		// refused so a value never sits in the container configuration.
		dsn, err := loadContainerDSN(dsnFile, cfg.DBDSN)
		if err != nil {
			return config{}, err
		}
		cfg.DBDSN = dsn
	} else if dsnFile != "" {
		return config{}, configError("MONEKO_DB_DSN_FILE is only read with MONEKO_RUNTIME=container; unset it or use MONEKO_DB_DSN")
	}
	if (cfg.Mode != "demo" && cfg.Mode != "auth") || (cfg.Mode == "demo" && cfg.PublicOrigin != "") || (cfg.Mode == "auth" && cfg.PublicOrigin == "") {
		return config{}, configError(hintMode)
	}
	if !listenAddrAllowed(cfg.Runtime, cfg.ListenAddr) {
		return config{}, configError(pick(cfg.Runtime == runtimeContainer, hintListenCont, hintListenHost))
	}
	if !otlpAllowed(cfg.Runtime, cfg.OTLPEndpoint) {
		return config{}, configError(pick(cfg.Runtime == runtimeContainer, hintOTLPCont, hintOTLPHost))
	}
	if cfg.DBDSN == "" {
		return config{}, configError("MONEKO_DB_DSN is required")
	}
	return cfg, nil
}

// readBoundedFile reads at most limit+1 bytes. It is a variable so tests can
// simulate an unreadable file; production uses the filesystem.
var readBoundedFile = func(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit+1))
}

// dsnFileError is one static hint for every secret-file failure: missing,
// relative, unreadable, oversized or blank. The path and the filesystem
// error are never reported.
var dsnFileError = configError("MONEKO_DB_DSN_FILE must be an absolute path to a readable file of at most 8 KiB holding the database DSN")

// loadContainerDSN reads the DSN from the secret file. Only a final newline
// is trimmed; any other whitespace is part of the value and must be intended.
func loadContainerDSN(path, envDSN string) (string, error) {
	if envDSN != "" {
		return "", configError("MONEKO_RUNTIME=container requires MONEKO_DB_DSN to be unset; set the DSN with MONEKO_DB_DSN_FILE instead")
	}
	if !filepath.IsAbs(path) {
		return "", dsnFileError
	}
	data, err := readBoundedFile(path, maxDSNFileBytes)
	if err != nil || int64(len(data)) > maxDSNFileBytes {
		return "", dsnFileError
	}
	dsn := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if dsn == "" {
		return "", dsnFileError
	}
	return dsn, nil
}

func configError(hint string) error { return &stageError{stage: "config", hint: hint} }

func pick(container bool, a, b string) string {
	if container {
		return a
	}
	return b
}

func envLookup(lookup func(string) string, name, fallback string) string {
	if v := lookup(name); v != "" {
		return v
	}
	return fallback
}

// numericHostPort accepts only a numeric IP and a valid port number.
func numericHostPort(value string) (net.IP, bool) {
	host, port, err := net.SplitHostPort(value)
	n, errPort := strconv.Atoi(port)
	ip := net.ParseIP(host)
	if err != nil || errPort != nil || ip == nil || n < 1 || n > 65535 {
		return nil, false
	}
	return ip, true
}

// listenAddrAllowed keeps the host runtime numeric-loopback only. The
// container runtime additionally allows the IPv4 wildcard and one explicitly
// configured numeric address. Hostnames, the IPv6 wildcard, multicast and
// unspecified addresses other than the IPv4 wildcard are always rejected.
func listenAddrAllowed(rt runtime, value string) bool {
	ip, ok := numericHostPort(value)
	if !ok {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	if rt != runtimeContainer || ip.To4() == nil && ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	if ip.IsUnspecified() {
		return ip.To4() != nil // exactly 0.0.0.0
	}
	return true
}

// otlpAllowed keeps the host runtime on numeric loopback. The container
// runtime additionally allows exactly the Compose Collector endpoint.
func otlpAllowed(rt runtime, value string) bool {
	if value == "" {
		return true
	}
	if rt == runtimeContainer && value == containerOTLPEndpoint {
		return true
	}
	ip, ok := numericHostPort(value)
	return ok && ip.IsLoopback()
}
