package logging

import (
	"bytes"
	"encoding/json"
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

	// JSON to stdout via "-"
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

	// Console/text alias to stderr
	opts2 := DefaultOptions()
	opts2.Output = "stderr"
	opts2.Format = "text"
	opts2.Level = "warn"

	l2, err := m.Build(opts2)
	if err != nil {
		t.Fatalf("Build stderr text failed: %v", err)
	}
	l2.Info("filtered info")
	l2.Warn("visible warn", zap.Int("status", 502))

	gotErr := errBuf.String()
	if strings.Contains(gotErr, "filtered info") {
		t.Fatalf("expected info log to be filtered at warn level, got %q", gotErr)
	}
	if !strings.Contains(gotErr, "WARN") || !strings.Contains(gotErr, "visible warn") || !strings.Contains(gotErr, `"status": 502`) {
		t.Fatalf("unexpected console log output: %q", gotErr)
	}

	if err := m.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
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

	// ~/ path expansion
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
	if !strings.Contains(string(data), "expanded path works") {
		t.Fatalf("unexpected file content: %q", string(data))
	}
}

func TestBuild_ValidationErrors(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		mod  func(*Options)
	}{
		{"invalid level", func(o *Options) { o.Level = "verbose" }},
		{"invalid format", func(o *Options) { o.Format = "xml" }},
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
