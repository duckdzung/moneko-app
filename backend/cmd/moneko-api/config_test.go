package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// containerEnv is a minimal valid container configuration: an HTTPS origin,
// the wildcard listener, the Compose Collector and a secret file holding the
// DSN. Cases override it.
func containerEnv(t *testing.T) map[string]string {
	t.Helper()
	env := containerEnvWith(dsnFileAt(t, "host=postgres dbname=pilot\n"))
	env["MONEKO_OTLP_ENDPOINT"] = "collector:4317"
	return env
}

// dsnFileAt writes content to a secret file under a fresh temp directory.
func dsnFileAt(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pilot_db_dsn")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func hostEnv() map[string]string {
	return map[string]string{"MONEKO_DB_DSN": "synth"}
}

type envCase struct {
	name  string
	base  map[string]string
	set   map[string]string
	unset []string
	ok    bool
	check func(t *testing.T, cfg config)
}

func runEnvCases(t *testing.T, cases []envCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{}
			for k, v := range tc.base {
				env[k] = v
			}
			for _, k := range tc.unset {
				delete(env, k)
			}
			for k, v := range tc.set {
				env[k] = v
			}
			cfg, err := loadConfig(func(name string) string { return env[name] })
			if tc.ok && err != nil {
				t.Fatalf("want accepted, got %v", err)
			}
			if !tc.ok {
				var failed *stageError
				if !errors.As(err, &failed) || failed.stage != "config" {
					t.Fatalf("want a config stageError, got %v", err)
				}
				return
			}
			if tc.check != nil {
				tc.check(t, cfg)
			}
		})
	}
}

func expect(listen, mode, origin, otlp string, rt runtime) func(*testing.T, config) {
	return func(t *testing.T, cfg config) {
		t.Helper()
		if cfg.ListenAddr != listen || cfg.Mode != mode || cfg.PublicOrigin != origin || cfg.OTLPEndpoint != otlp || cfg.Runtime != rt {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	}
}

func TestContainerRuntimeRejectsUnsafeCombinations(t *testing.T) {
	base := containerEnv(t)
	// The baseline must be valid, or every rejection below would be vacuous.
	runEnvCases(t, []envCase{{name: "baseline container configuration is valid", base: base, ok: true}})
	runEnvCases(t, withBase(base, []envCase{
		{name: "mode unset falls back to nothing", unset: []string{"MONEKO_MODE"}},
		{name: "mode empty", set: map[string]string{"MONEKO_MODE": ""}},
		{name: "mode demo is never available", set: map[string]string{"MONEKO_MODE": "demo"}, unset: []string{"MONEKO_PUBLIC_ORIGIN"}},
		{name: "mode demo with origin", set: map[string]string{"MONEKO_MODE": "demo"}},
		{name: "unknown mode", set: map[string]string{"MONEKO_MODE": "Auth"}},
		{name: "origin missing", unset: []string{"MONEKO_PUBLIC_ORIGIN"}},
		{name: "origin http", set: map[string]string{"MONEKO_PUBLIC_ORIGIN": "http://app.moneko.test"}},
		{name: "origin with path", set: map[string]string{"MONEKO_PUBLIC_ORIGIN": "https://app.moneko.test/app"}},
		{name: "origin with userinfo", set: map[string]string{"MONEKO_PUBLIC_ORIGIN": "https://user@app.moneko.test"}},
		{name: "origin with query", set: map[string]string{"MONEKO_PUBLIC_ORIGIN": "https://app.moneko.test?x=1"}},
		{name: "origin with fragment", set: map[string]string{"MONEKO_PUBLIC_ORIGIN": "https://app.moneko.test#f"}},
		{name: "origin with malformed port", set: map[string]string{"MONEKO_PUBLIC_ORIGIN": "https://app.moneko.test:443x"}},
		{name: "origin with two origins", set: map[string]string{"MONEKO_PUBLIC_ORIGIN": "https://a.test, https://b.test"}},
		{name: "origin scheme only", set: map[string]string{"MONEKO_PUBLIC_ORIGIN": "https://"}},
		{name: "listen hostname", set: map[string]string{"MONEKO_LISTEN_ADDR": "0.0.0.0.example:18080"}},
		{name: "listen ipv6 wildcard", set: map[string]string{"MONEKO_LISTEN_ADDR": "[::]:18080"}},
		{name: "listen multicast", set: map[string]string{"MONEKO_LISTEN_ADDR": "224.0.0.1:18080"}},
		{name: "listen no port", set: map[string]string{"MONEKO_LISTEN_ADDR": "0.0.0.0"}},
		{name: "listen port zero", set: map[string]string{"MONEKO_LISTEN_ADDR": "0.0.0.0:0"}},
		{name: "otlp other hostname", set: map[string]string{"MONEKO_OTLP_ENDPOINT": "collector.example:4317"}},
		{name: "otlp other port on collector", set: map[string]string{"MONEKO_OTLP_ENDPOINT": "collector:14317"}},
		{name: "otlp other service name", set: map[string]string{"MONEKO_OTLP_ENDPOINT": "otel:4317"}},
		{name: "otlp public address", set: map[string]string{"MONEKO_OTLP_ENDPOINT": "203.0.113.10:4317"}},
		{name: "dsn in environment", set: map[string]string{"MONEKO_DB_DSN": "synth"}},
	}))
}

// withBase puts every case on base, so a rejection can only come from the
// case override and not from an otherwise empty environment.
func withBase(base map[string]string, cases []envCase) []envCase {
	for i := range cases {
		cases[i].base = base
	}
	return cases
}

// containerEnvWith is containerEnv without telemetry, reading the DSN from path.
func containerEnvWith(path string) map[string]string {
	env := map[string]string{
		"MONEKO_RUNTIME":       "container",
		"MONEKO_MODE":          "auth",
		"MONEKO_PUBLIC_ORIGIN": "https://app.moneko.test",
		"MONEKO_LISTEN_ADDR":   "0.0.0.0:18080",
		"MONEKO_OTLP_ENDPOINT": "collector:4317",
	}
	env["MONEKO_DB_DSN_FILE"] = path
	return env
}

// dsnFile is a container environment whose secret file holds content.
func dsnFile(t *testing.T, content string) map[string]string {
	return containerEnvWith(dsnFileAt(t, content))
}

func TestContainerDSNFile(t *testing.T) {
	t.Run("accepted contents", func(t *testing.T) {
		for content, want := range map[string]string{
			"host=postgres dbname=pilot":     "host=postgres dbname=pilot",
			"host=postgres dbname=pilot\n":   "host=postgres dbname=pilot",
			"host=postgres dbname=pilot\r\n": "host=postgres dbname=pilot",
			"host=postgres dbname=pilot\n\n": "host=postgres dbname=pilot\n",
			"  host=postgres  ":              "  host=postgres  ",
			"sslrootcert=a b\ncert=b":        "sslrootcert=a b\ncert=b",
		} {
			env := dsnFile(t, content)
			cfg, err := loadConfig(func(name string) string { return env[name] })
			if err != nil || cfg.DBDSN != want {
				t.Fatalf("content %q: got %q, %v", content, cfg.DBDSN, err)
			}
		}
	})

	t.Run("rejected", func(t *testing.T) {
		env := dsnFile(t, "host=postgres dbname=pilot")
		runEnvCases(t, []envCase{
			{name: "file unset", base: env, unset: []string{"MONEKO_DB_DSN_FILE"}},
			{name: "file empty", base: env, set: map[string]string{"MONEKO_DB_DSN_FILE": ""}},
			{name: "relative path", base: env, set: map[string]string{"MONEKO_DB_DSN_FILE": "run/secrets/pilot_db_dsn"}},
			{name: "missing file", base: containerEnvWith(filepath.Join(t.TempDir(), "absent"))},
			{name: "directory", base: containerEnvWith(t.TempDir())},
			{name: "blank file", base: dsnFile(t, "")},
			{name: "newline only", base: dsnFile(t, "\n")},
			{name: "oversized file", base: dsnFile(t, strings.Repeat("x", maxDSNFileBytes+1))},
			{name: "environment dsn beside file", base: env, set: map[string]string{"MONEKO_DB_DSN": "synth"}},
		})
	})

	t.Run("hint never contains the path or the error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "absent-secret-name")
		_, err := loadConfig(func(name string) string { return containerEnvWith(path)[name] })
		if err == nil || strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "absent-secret-name") {
			t.Fatalf("hint leaks the path: %v", err)
		}
	})

	t.Run("oversized is refused without reading the whole file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "big")
		if err := os.WriteFile(path, []byte(strings.Repeat("x", 1<<20)), 0o600); err != nil {
			t.Fatal(err)
		}
		original := readBoundedFile
		defer func() { readBoundedFile = original }()
		readBoundedFile = func(p string, limit int64) ([]byte, error) {
			data, err := original(p, limit)
			if int64(len(data)) > limit+1 {
				t.Fatalf("read %d bytes, limit %d", len(data), limit)
			}
			return data, err
		}
		_, err := loadConfig(func(name string) string { return containerEnvWith(path)[name] })
		var failed *stageError
		if !errors.As(err, &failed) || failed.stage != "config" {
			t.Fatalf("want a config stageError, got %v", err)
		}
	})
}

func TestHostRuntimeDSNUnchanged(t *testing.T) {
	env := hostEnv()
	env["MONEKO_LISTEN_ADDR"] = ""
	env["MONEKO_DB_DSN"] = "host=127.0.0.1 dbname=demo"
	cfg, err := loadConfig(func(name string) string { return env[name] })
	if err != nil || cfg.DBDSN != "host=127.0.0.1 dbname=demo" {
		t.Fatalf("host env DSN: %q, %v", cfg.DBDSN, err)
	}
	runEnvCases(t, []envCase{{name: "dsn file not read on host", base: env, set: map[string]string{"MONEKO_DB_DSN_FILE": "/run/secrets/pilot_db_dsn"}}})
}

func TestContainerRuntimeAccepts(t *testing.T) {
	runEnvCases(t, []envCase{
		{name: "wildcard ipv4 and compose collector", base: containerEnv(t), ok: true, check: expect("0.0.0.0:18080", "auth", "https://app.moneko.test", "collector:4317", runtimeContainer)},
		{name: "explicit container address", base: containerEnv(t), set: map[string]string{"MONEKO_LISTEN_ADDR": "172.20.0.10:18080"}, ok: true, check: expect("172.20.0.10:18080", "auth", "https://app.moneko.test", "collector:4317", runtimeContainer)},
		{name: "explicit ipv6 container address", base: containerEnv(t), set: map[string]string{"MONEKO_LISTEN_ADDR": "[fd00::10]:18080"}, ok: true},
		{name: "loopback still allowed", base: containerEnv(t), set: map[string]string{"MONEKO_LISTEN_ADDR": "127.0.0.1:18080"}, ok: true},
		{name: "otlp optional", base: containerEnv(t), unset: []string{"MONEKO_OTLP_ENDPOINT"}, ok: true, check: expect("0.0.0.0:18080", "auth", "https://app.moneko.test", "", runtimeContainer)},
		{name: "otlp numeric loopback still allowed", base: containerEnv(t), set: map[string]string{"MONEKO_OTLP_ENDPOINT": "127.0.0.1:14317"}, ok: true},
		{name: "listen default loopback", base: containerEnv(t), unset: []string{"MONEKO_LISTEN_ADDR"}, ok: true, check: expect("127.0.0.1:18080", "auth", "https://app.moneko.test", "collector:4317", runtimeContainer)},
	})
}

func TestHostRuntimeUnchanged(t *testing.T) {
	runEnvCases(t, []envCase{
		{name: "defaults to demo on loopback", base: hostEnv(), ok: true, check: expect("127.0.0.1:18080", "demo", "", "", runtimeHost)},
		{name: "runtime host explicit", base: hostEnv(), set: map[string]string{"MONEKO_RUNTIME": "host"}, ok: true, check: expect("127.0.0.1:18080", "demo", "", "", runtimeHost)},
		{name: "auth on loopback", base: hostEnv(), set: map[string]string{"MONEKO_MODE": "auth", "MONEKO_PUBLIC_ORIGIN": "https://app.moneko.test"}, ok: true, check: expect("127.0.0.1:18080", "auth", "https://app.moneko.test", "", runtimeHost)},
		{name: "loopback otlp", base: hostEnv(), set: map[string]string{"MONEKO_OTLP_ENDPOINT": "127.0.0.1:14317"}, ok: true},
		{name: "wildcard refused", base: hostEnv(), set: map[string]string{"MONEKO_LISTEN_ADDR": "0.0.0.0:18080"}},
		{name: "wildcard refused in auth", base: hostEnv(), set: map[string]string{"MONEKO_LISTEN_ADDR": "0.0.0.0:18080", "MONEKO_MODE": "auth", "MONEKO_PUBLIC_ORIGIN": "https://app.moneko.test"}},
		{name: "other numeric loopback still allowed", base: hostEnv(), set: map[string]string{"MONEKO_LISTEN_ADDR": "127.0.0.2:18080"}, ok: true},
		{name: "non loopback refused", base: hostEnv(), set: map[string]string{"MONEKO_LISTEN_ADDR": "192.168.1.2:18080"}},
		{name: "compose collector refused", base: hostEnv(), set: map[string]string{"MONEKO_OTLP_ENDPOINT": "collector:4317"}},
		{name: "localhost refused", base: hostEnv(), set: map[string]string{"MONEKO_OTLP_ENDPOINT": "localhost:14317"}},
		{name: "demo with origin refused", base: hostEnv(), set: map[string]string{"MONEKO_PUBLIC_ORIGIN": "https://app.moneko.test"}},
		{name: "unknown runtime refused", base: hostEnv(), set: map[string]string{"MONEKO_RUNTIME": "Container"}},
		{name: "dsn required", base: map[string]string{}},
	})
}

// The container origin check is the adapter's rule, so it rejects exactly
// what the router rejects, before any database is opened.
func TestContainerOriginMatchesRouterRule(t *testing.T) {
	for _, origin := range []string{"https://app.moneko.test/app", "https://user@app.moneko.test", "https://app.moneko.test?x=1", "https://app.moneko.test:443x"} {
		env := containerEnv(t)
		env["MONEKO_PUBLIC_ORIGIN"] = origin
		_, err := loadConfig(func(name string) string { return env[name] })
		if err == nil {
			t.Fatalf("loadConfig accepted %q, which the router refuses", origin)
		}
	}
	for _, origin := range []string{"https://app.moneko.test", "https://App.Moneko.Test:443/", "https://app.moneko.test/"} {
		env := containerEnv(t)
		env["MONEKO_PUBLIC_ORIGIN"] = origin
		if _, err := loadConfig(func(name string) string { return env[name] }); err != nil {
			t.Fatalf("loadConfig rejected %q, which the router accepts: %v", origin, err)
		}
	}
}
