package logging

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

type bufferSyncer struct {
	bytes.Buffer
}

func (b *bufferSyncer) Sync() error { return nil }

func TestBuild_StdioAndFormats(t *testing.T) {
	var outBuf, errBuf bufferSyncer
	m := NewManager()
	m.stdout = zapcore.Lock(&outBuf)
	m.stderr = zapcore.Lock(&errBuf)

	// Explicit JSON to stdout via "-"
	opts := DefaultOptions()
	opts.Output = "-"
	opts.Format = "json"
	opts.Level = "debug"

	l, err := m.Build(opts)
	if err != nil {
		t.Fatalf("Build stdout json failed: %v", err)
	}
	l.Named("proxy").Info("proxy request",
		zap.String("method", "CONNECT"),
		zap.String("target", "example.com:443"),
		zap.Duration("dur", 150*time.Millisecond),
	)

	var rec map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(outBuf.Bytes()), &rec); err != nil {
		t.Fatalf("expected valid JSON log, got %q: %v", outBuf.String(), err)
	}
	if rec["logger"] != "proxy" || rec["method"] != "CONNECT" || rec["target"] != "example.com:443" {
		t.Fatalf("unexpected JSON record: %+v", rec)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("expected stderr to stay empty, got %q", errBuf.String())
	}

	// Default format on stderr is Squid-style console
	opts2 := DefaultOptions()
	opts2.Output = "stderr"
	opts2.Level = "warn"

	l2, err := m.Build(opts2)
	if err != nil {
		t.Fatalf("Build stderr console failed: %v", err)
	}
	l2.Info("filtered info")
	l2.Warn("visible warn", zap.Int("status", 502))

	gotErr := errBuf.String()
	if strings.Contains(gotErr, "filtered info") {
		t.Fatalf("expected info log to be filtered at warn level, got %q", gotErr)
	}
	if !strings.Contains(gotErr, "WARN ") || !strings.Contains(gotErr, "visible warn status=502") {
		t.Fatalf("unexpected console log output: %q", gotErr)
	}
	if strings.Contains(gotErr, "{") {
		t.Fatalf("expected console log without JSON braces, got %q", gotErr)
	}

	if err := m.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestBuild_SquidConsoleAndDefaultFileJSON(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "combined.log")

	var outBuf, errBuf bufferSyncer
	m := NewManager()
	m.stdout = zapcore.Lock(&outBuf)
	m.stderr = zapcore.Lock(&errBuf)

	// Default options: output="stdio", format="" (auto: console for stdio, json for files).
	opts := DefaultOptions()
	if opts.Output != "stdio" || opts.Format != "" {
		t.Fatalf("unexpected defaults: %+v", opts)
	}
	opts.Output = "stdio," + filePath
	opts.Level = "debug"

	l, err := m.Build(opts)
	if err != nil {
		t.Fatalf("Build stdio+file failed: %v", err)
	}
	if !l.Core().Enabled(zapcore.DebugLevel) {
		t.Fatal("expected DebugLevel to be enabled for stdio debug logger")
	}

	proxyLog := l.Named("proxy")
	proxyLog.Debug("connect open",
		zap.String("target", "github.com:443"),
		zap.String("route", "upstream"),
		zap.Duration("dial_dur", 42*time.Millisecond),
	)
	proxyLog.Info("proxy request",
		zap.String("method", "CONNECT"),
		zap.String("target", "github.com:443"),
		zap.String("route", "upstream"),
		zap.String("proto", "h2"),
		zap.String("rule", "gfwlist"),
		zap.Int("status", 200),
		zap.Int64("tx", 2156),
		zap.Int64("rx", 4275),
		zap.Duration("dur", 569669666*time.Nanosecond),
		zap.String("client", "[::1]:54272"),
	)
	proxyLog.Error("proxy request",
		zap.String("method", "CONNECT"),
		zap.String("target", "blocked.example:443"),
		zap.String("route", "upstream"),
		zap.String("proto", "auto"),
		zap.String("rule", "custom"),
		zap.Int("status", 502),
		zap.Int64("tx", 0),
		zap.Int64("rx", 0),
		zap.Duration("dur", 3567*time.Millisecond),
		zap.String("client", "127.0.0.1:50000"),
		zap.Error(errors.New("dial timeout")),
	)

	if err := m.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// stdout receives DEBUG + INFO in Squid-style console format
	gotOut := outBuf.String()
	if !strings.Contains(gotOut, "DEBUG [proxy] connect open target=github.com:443 route=upstream dial_dur=42ms") {
		t.Fatalf("unexpected debug console output on stdout: %q", gotOut)
	}
	if !strings.Contains(gotOut, "INFO  [proxy] 570ms [::1]:54272 UPSTREAM/200 2156/4275 CONNECT github.com:443 proto=h2 rule=gfwlist") {
		t.Fatalf("unexpected Squid-style proxy console line on stdout: %q", gotOut)
	}
	if strings.Contains(gotOut, "blocked.example") {
		t.Fatalf("unexpected ERROR entry on stdout: %q", gotOut)
	}

	// stderr receives ERROR in Squid-style console format
	gotErr := errBuf.String()
	if !strings.Contains(gotErr, `ERROR [proxy] 3.57s 127.0.0.1:50000 UPSTREAM/502 0/0 CONNECT blocked.example:443 proto=auto rule=custom err="dial timeout"`) {
		t.Fatalf("unexpected Squid-style error line on stderr: %q", gotErr)
	}
	if strings.Contains(gotErr, "github.com") {
		t.Fatalf("unexpected DEBUG/INFO entry on stderr: %q", gotErr)
	}

	// File receives ALL enabled levels in JSON Lines format by default
	fileBytes, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("read combined file: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(fileBytes)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSON lines in file, got %d: %q", len(lines), string(fileBytes))
	}
	for i, ln := range lines {
		var rec map[string]any
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("file line %d is not valid JSON (%q): %v", i, ln, err)
		}
	}
}

func TestBuild_ExplicitConsoleFormatOnFile(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "squid.log")

	m := NewManager()
	opts := DefaultOptions()
	opts.Output = logPath
	opts.Format = "console"

	l, err := m.Build(opts)
	if err != nil {
		t.Fatalf("Build file console failed: %v", err)
	}
	l.Named("proxy").Info("proxy request",
		zap.String("method", "GET"),
		zap.String("target", "http://example.com/"),
		zap.String("route", "direct"),
		zap.String("proto", "direct"),
		zap.String("rule", "default"),
		zap.Int("status", 200),
		zap.Int64("tx", 0),
		zap.Int64("rx", 1256),
		zap.Duration("dur", 85*time.Millisecond),
		zap.String("client", "127.0.0.1:54322"),
	)
	if err := m.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if !strings.Contains(string(data), "INFO  [proxy] 85ms 127.0.0.1:54322 DIRECT/200 0/1256 GET http://example.com/ proto=direct rule=default") {
		t.Fatalf("unexpected console file line: %q", string(data))
	}
}

func TestBuild_FileMultiOutputAndRotation(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "nested", "proxy.log")

	var errBuf bufferSyncer
	m := NewManager()
	m.stderr = zapcore.Lock(&errBuf)

	opts := DefaultOptions()
	opts.Output = "stderr," + logPath
	opts.Format = "json"
	opts.MaxSizeMB = 1
	opts.MaxBackups = 3
	opts.MaxAgeDays = 7

	l, err := m.Build(opts)
	if err != nil {
		t.Fatalf("Build multi-output failed: %v", err)
	}
	l.Info("first entry", zap.String("route", "upstream"))

	// Building a second logger targeting the same file path shares the rotator.
	opts2 := opts
	opts2.Output = logPath
	opts2.Level = "debug"
	l2, err := m.Build(opts2)
	if err != nil {
		t.Fatalf("Build second logger for same file failed: %v", err)
	}
	if len(m.rotators) != 1 {
		t.Fatalf("expected shared rotator count 1, got %d", len(m.rotators))
	}
	l2.Debug("second debug entry")

	// Force rotation via Rotate() (used on SIGHUP).
	if err := m.Rotate(); err != nil {
		t.Fatalf("Rotate failed: %v", err)
	}
	l.Info("after rotate")

	if err := m.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Verify file permissions are 0600 (owner read/write only).
	info, err := os.Stat(logPath)
	if err != nil {
		t.Fatalf("stat logPath: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("log file mode = %o, want 0600", perm)
	}

	// Verify current file has post-rotation entry and directory has a rotated backup file.
	afterBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read logPath: %v", err)
	}
	if !strings.Contains(string(afterBytes), "after rotate") {
		t.Fatalf("expected post-rotation log in current file, got %q", string(afterBytes))
	}

	entries, err := os.ReadDir(filepath.Dir(logPath))
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) < 2 {
		t.Fatalf("expected rotated backup alongside current log file, found %d entries", len(entries))
	}

	// Verify stderr also received the multi-output logs.
	if !strings.Contains(errBuf.String(), "first entry") || !strings.Contains(errBuf.String(), "after rotate") {
		t.Fatalf("expected stderr to mirror logs, got %q", errBuf.String())
	}
}

func TestBuild_HomeDirExpansionAndOff(t *testing.T) {
	home := t.TempDir()
	m := NewManager()
	m.homeDir = func() (string, error) { return home, nil }

	// Disabled logger
	offOpts := DefaultOptions()
	offOpts.Output = "off"
	nop, err := m.Build(offOpts)
	if err != nil {
		t.Fatalf("Build off failed: %v", err)
	}
	if nop.Core().Enabled(zapcore.ErrorLevel) {
		t.Fatal("expected disabled logger to be nop")
	}

	// ~/ path expansion (defaults to JSON for file output)
	fileOpts := DefaultOptions()
	fileOpts.Output = "~/logs/access.log"
	l, err := m.Build(fileOpts)
	if err != nil {
		t.Fatalf("Build ~/ path failed: %v", err)
	}
	l.Info("expanded path works")
	if err := m.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(home, "logs", "access.log"))
	if err != nil {
		t.Fatalf("expected log file under expanded home dir: %v", err)
	}
	var rec map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(data), &rec); err != nil {
		t.Fatalf("expected JSON log in file by default, got %q: %v", string(data), err)
	}
	if rec["msg"] != "expanded path works" {
		t.Fatalf("unexpected file JSON record: %+v", rec)
	}
}

func TestDescribeFormat(t *testing.T) {
	cases := []struct {
		output, format, want string
	}{
		{"stdio", "", "console"},
		{"stdout", "", "console"},
		{"stderr", "", "console"},
		{"/tmp/a.log", "", "json"},
		{"stdio,/tmp/a.log", "", "stdio=console,file=json"},
		{"/tmp/a.log", "console", "console"},
		{"stdio", "json", "json"},
		{"off", "", "off"},
	}
	for _, tc := range cases {
		if got := DescribeFormat(tc.output, tc.format); got != tc.want {
			t.Errorf("DescribeFormat(%q, %q) = %q, want %q", tc.output, tc.format, got, tc.want)
		}
	}
}

func TestBuild_ValidationErrors(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		mod  func(*Options)
	}{
		{"invalid level", func(o *Options) { o.Level = "verbose" }},
		{"invalid format xml", func(o *Options) { o.Format = "xml" }},
		{"unsupported format text", func(o *Options) { o.Format = "text" }},
		{"negative max size", func(o *Options) { o.MaxSizeMB = -1 }},
		{"negative max backups", func(o *Options) { o.MaxBackups = -1 }},
		{"negative max age", func(o *Options) { o.MaxAgeDays = -1 }},
		{"off combined with stderr", func(o *Options) { o.Output = "off,stderr" }},
		{"only commas", func(o *Options) { o.Output = " , , " }},
		{"bare tilde", func(o *Options) { o.Output = "~" }},
		{"directory path", func(o *Options) { o.Output = dir }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager()
			opts := DefaultOptions()
			tc.mod(&opts)
			if _, err := m.Build(opts); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}
