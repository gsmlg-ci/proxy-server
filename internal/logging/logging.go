package logging

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"
)

const (
	DefaultOutput     = "stdio"
	DefaultFormat     = "" // auto: console for stdio targets, json for file targets
	DefaultLevel      = "info"
	DefaultMaxSizeMB  = 50
	DefaultMaxBackups = 5
	DefaultMaxAgeDays = 14
)

// Options configures a zap logger and optional lumberjack file rotation.
type Options struct {
	Output     string
	Format     string
	Level      string
	MaxSizeMB  int
	MaxBackups int
	MaxAgeDays int
	Compress   bool
}

// DefaultOptions returns the built-in default logging options.
func DefaultOptions() Options {
	return Options{
		Output:     DefaultOutput,
		Format:     DefaultFormat,
		Level:      DefaultLevel,
		MaxSizeMB:  DefaultMaxSizeMB,
		MaxBackups: DefaultMaxBackups,
		MaxAgeDays: DefaultMaxAgeDays,
		Compress:   false,
	}
}

// ParseLevel validates and converts a log level name into a zapcore.Level.
func ParseLevel(raw string) (zapcore.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return zapcore.InfoLevel, nil
	case "debug":
		return zapcore.DebugLevel, nil
	case "warn", "warning":
		return zapcore.WarnLevel, nil
	case "error":
		return zapcore.ErrorLevel, nil
	default:
		return zapcore.InfoLevel, fmt.Errorf("unsupported log level %q (expected debug, info, warn, or error)", raw)
	}
}

// NormalizeFormat validates and normalizes a log format name.
// Empty string or "auto" selects the per-target default: console for stdio, json for files.
func NormalizeFormat(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return "", nil
	case "console":
		return "console", nil
	case "json":
		return "json", nil
	default:
		return "", fmt.Errorf("unsupported log format %q (expected console or json)", raw)
	}
}

// DescribeFormat returns the effective format label for output/format for display in startup logs.
func DescribeFormat(output, format string) string {
	norm, err := NormalizeFormat(format)
	if err != nil {
		return format
	}
	if norm != "" {
		return norm
	}
	targets, disabled, err := parseTargets(output)
	if err != nil {
		return "auto"
	}
	if disabled {
		return "off"
	}
	var hasStdio, hasFile bool
	for _, t := range targets {
		switch t {
		case "stdio", "stdout", "stderr":
			hasStdio = true
		default:
			hasFile = true
		}
	}
	switch {
	case hasStdio && hasFile:
		return "stdio=console,file=json"
	case hasFile:
		return "json"
	default:
		return "console"
	}
}

type managedRotator struct {
	lj     *lumberjack.Logger
	syncer zapcore.WriteSyncer
}

// Manager builds zap loggers and tracks shared lumberjack rotators for clean rotation and shutdown.
type Manager struct {
	mu       sync.Mutex
	rotators map[string]*managedRotator
	loggers  []*zap.Logger
	stdout   zapcore.WriteSyncer
	stderr   zapcore.WriteSyncer
	homeDir  func() (string, error)
}

// NewManager creates a Manager backed by os.Stdout and os.Stderr.
func NewManager() *Manager {
	return &Manager{
		rotators: make(map[string]*managedRotator),
		stdout:   zapcore.Lock(os.Stdout),
		stderr:   zapcore.Lock(os.Stderr),
		homeDir:  os.UserHomeDir,
	}
}

// Build constructs a *zap.Logger from opts and registers any created file rotators with m.
func (m *Manager) Build(opts Options) (*zap.Logger, error) {
	if opts.MaxSizeMB < 0 {
		return nil, fmt.Errorf("invalid log max_size_mb %d: must be >= 0", opts.MaxSizeMB)
	}
	if opts.MaxBackups < 0 {
		return nil, fmt.Errorf("invalid log max_backups %d: must be >= 0", opts.MaxBackups)
	}
	if opts.MaxAgeDays < 0 {
		return nil, fmt.Errorf("invalid log max_age_days %d: must be >= 0", opts.MaxAgeDays)
	}

	level, err := ParseLevel(opts.Level)
	if err != nil {
		return nil, err
	}

	format, err := NormalizeFormat(opts.Format)
	if err != nil {
		return nil, err
	}

	targets, disabled, err := parseTargets(opts.Output)
	if err != nil {
		return nil, err
	}
	if disabled {
		return zap.NewNop(), nil
	}

	stdioFormat := format
	if stdioFormat == "" {
		stdioFormat = "console"
	}
	fileFormat := format
	if fileFormat == "" {
		fileFormat = "json"
	}
	stdioEncoder := buildEncoder(stdioFormat)
	fileEncoder := buildEncoder(fileFormat)

	m.mu.Lock()
	defer m.mu.Unlock()

	var useStdio, useStdout, useStderr bool
	seenFiles := make(map[string]struct{}, len(targets))
	fileSyncers := make([]zapcore.WriteSyncer, 0, len(targets))
	for _, target := range targets {
		switch target {
		case "stdio":
			useStdio = true
		case "stdout":
			useStdout = true
		case "stderr":
			useStderr = true
		default:
			resolved, err := m.resolveFilePath(target)
			if err != nil {
				return nil, err
			}
			if _, ok := seenFiles[resolved]; ok {
				continue
			}
			seenFiles[resolved] = struct{}{}

			rotator, err := m.getOrCreateRotatorLocked(resolved, opts)
			if err != nil {
				return nil, err
			}
			fileSyncers = append(fileSyncers, rotator.syncer)
		}
	}

	stdioAllSyncers := make([]zapcore.WriteSyncer, 0, 2)
	if useStdout {
		stdioAllSyncers = append(stdioAllSyncers, m.stdout)
	}
	if useStderr {
		stdioAllSyncers = append(stdioAllSyncers, m.stderr)
	}

	cores := make([]zapcore.Core, 0, 4)
	if len(stdioAllSyncers) > 0 {
		ws := stdioAllSyncers[0]
		if len(stdioAllSyncers) > 1 {
			ws = zapcore.NewMultiWriteSyncer(stdioAllSyncers...)
		}
		cores = append(cores, zapcore.NewCore(stdioEncoder.Clone(), ws, level))
	}
	if useStdio && !useStdout && level < zapcore.WarnLevel {
		infoEnabler := zap.LevelEnablerFunc(func(lvl zapcore.Level) bool {
			return lvl >= level && lvl < zapcore.WarnLevel
		})
		cores = append(cores, zapcore.NewCore(stdioEncoder.Clone(), m.stdout, infoEnabler))
	}
	if useStdio && !useStderr {
		errEnabler := zap.LevelEnablerFunc(func(lvl zapcore.Level) bool {
			return lvl >= level && lvl >= zapcore.WarnLevel
		})
		cores = append(cores, zapcore.NewCore(stdioEncoder.Clone(), m.stderr, errEnabler))
	}
	if len(fileSyncers) > 0 {
		ws := fileSyncers[0]
		if len(fileSyncers) > 1 {
			ws = zapcore.NewMultiWriteSyncer(fileSyncers...)
		}
		cores = append(cores, zapcore.NewCore(fileEncoder.Clone(), ws, level))
	}

	core := cores[0]
	if len(cores) > 1 {
		core = zapcore.NewTee(cores...)
	}
	logger := zap.New(core)
	m.loggers = append(m.loggers, logger)
	return logger, nil
}

// Rotate forces rotation on all active lumberjack file loggers managed by m (e.g. on SIGHUP).
func (m *Manager) Rotate() error {
	m.mu.Lock()
	rotators := make([]*lumberjack.Logger, 0, len(m.rotators))
	for _, r := range m.rotators {
		rotators = append(rotators, r.lj)
	}
	m.mu.Unlock()

	var errs []error
	for _, lj := range rotators {
		if err := lj.Rotate(); err != nil {
			errs = append(errs, fmt.Errorf("rotate %s: %w", lj.Filename, err))
		}
	}
	return errors.Join(errs...)
}

// Close flushes all managed zap loggers and closes all underlying lumberjack files.
// Standard output and standard error are never closed.
func (m *Manager) Close() error {
	m.mu.Lock()
	loggers := append([]*zap.Logger(nil), m.loggers...)
	rotators := make([]*lumberjack.Logger, 0, len(m.rotators))
	for _, r := range m.rotators {
		rotators = append(rotators, r.lj)
	}
	m.loggers = nil
	m.rotators = make(map[string]*managedRotator)
	m.mu.Unlock()

	var errs []error
	for _, l := range loggers {
		if err := l.Sync(); err != nil && !isBenignSyncError(err) {
			errs = append(errs, err)
		}
	}
	for _, lj := range rotators {
		if err := lj.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close %s: %w", lj.Filename, err))
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) resolveFilePath(raw string) (string, error) {
	path := strings.TrimSpace(raw)
	if path == "~" {
		return "", errors.New("log output path cannot be home directory '~'")
	}
	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		home, err := m.homeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory for log path %q: %w", raw, err)
		}
		path = filepath.Join(home, path[2:])
	}
	cleaned := filepath.Clean(path)
	if abs, err := filepath.Abs(cleaned); err == nil {
		cleaned = abs
	}
	return cleaned, nil
}

func (m *Manager) getOrCreateRotatorLocked(path string, opts Options) (*managedRotator, error) {
	if existing, ok := m.rotators[path]; ok {
		return existing, nil
	}

	if err := ensureWritableFile(path); err != nil {
		return nil, err
	}

	lj := &lumberjack.Logger{
		Filename:   path,
		MaxSize:    opts.MaxSizeMB,
		MaxBackups: opts.MaxBackups,
		MaxAge:     opts.MaxAgeDays,
		LocalTime:  true,
		Compress:   opts.Compress,
	}
	r := &managedRotator{
		lj:     lj,
		syncer: zapcore.Lock(zapcore.AddSync(lj)),
	}
	m.rotators[path] = r
	return r, nil
}

func ensureWritableFile(path string) error {
	if info, err := os.Stat(path); err == nil {
		if info.IsDir() {
			return fmt.Errorf("log output path %q is a directory", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat log file %q: %w", path, err)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create log directory %q: %w", dir, err)
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open log file %q: %w", path, err)
	}
	return f.Close()
}

func parseTargets(raw string) ([]string, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []string{DefaultOutput}, false, nil
	}

	parts := strings.Split(trimmed, ",")
	targets := make([]string, 0, len(parts))
	sawOff := false
	for _, p := range parts {
		token := strings.TrimSpace(p)
		if token == "" {
			continue
		}
		switch strings.ToLower(token) {
		case "off", "none", "discard":
			sawOff = true
		case "stdio":
			targets = append(targets, "stdio")
		case "stdout", "-":
			targets = append(targets, "stdout")
		case "stderr":
			targets = append(targets, "stderr")
		default:
			targets = append(targets, token)
		}
	}

	if sawOff {
		if len(targets) > 0 {
			return nil, false, fmt.Errorf("invalid log output %q: cannot combine off/none with other targets", raw)
		}
		return nil, true, nil
	}
	if len(targets) == 0 {
		return nil, false, fmt.Errorf("invalid log output %q: no targets specified", raw)
	}
	return targets, false, nil
}

func buildEncoder(format string) zapcore.Encoder {
	if format == "json" {
		return zapcore.NewJSONEncoder(zapcore.EncoderConfig{
			TimeKey:        "ts",
			LevelKey:       "level",
			NameKey:        "logger",
			MessageKey:     "msg",
			LineEnding:     zapcore.DefaultLineEnding,
			EncodeLevel:    zapcore.LowercaseLevelEncoder,
			EncodeTime:     zapcore.ISO8601TimeEncoder,
			EncodeDuration: zapcore.MillisDurationEncoder,
			EncodeName:     zapcore.FullNameEncoder,
		})
	}
	return newConsoleEncoder()
}

func isBenignSyncError(err error) bool {
	return errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.ENOTTY) ||
		errors.Is(err, syscall.EBADF) ||
		errors.Is(err, syscall.ENODEV) ||
		errors.Is(err, os.ErrInvalid)
}
