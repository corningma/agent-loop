package core

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// LogLevel orders verbosity.
type LogLevel int

const (
	LevelDebug LogLevel = iota
	LevelInfo
	LevelWarn
	LevelError
	LevelSilent
)

// ParseLogLevel maps config strings to LogLevel.
func ParseLogLevel(s string) LogLevel {
	switch s {
	case "debug":
		return LevelDebug
	case "info":
		return LevelInfo
	case "warn":
		return LevelWarn
	case "error":
		return LevelError
	case "silent":
		return LevelSilent
	default:
		return LevelInfo
	}
}

func (l LogLevel) String() string {
	switch l {
	case LevelDebug:
		return "debug"
	case LevelInfo:
		return "info"
	case LevelWarn:
		return "warn"
	case LevelError:
		return "error"
	default:
		return "silent"
	}
}

// Logger is the framework's structured logger. Implementations must be safe for
// concurrent use because runs execute in parallel goroutines.
type Logger interface {
	Debug(msg string, fields map[string]any)
	Info(msg string, fields map[string]any)
	Warn(msg string, fields map[string]any)
	Error(msg string, fields map[string]any)
	With(bindings map[string]any) Logger
}

type logger struct {
	mu       sync.Mutex
	level    LogLevel
	json     bool
	out      io.Writer
	errOut   io.Writer
	bindings map[string]any
}

// LoggerOptions configures the default logger.
type LoggerOptions struct {
	Level    LogLevel
	JSON     bool
	Out      io.Writer
	ErrOut   io.Writer
	Bindings map[string]any
}

// NewLogger builds a logger writing one JSON object per line.
func NewLogger(opts LoggerOptions) Logger {
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.ErrOut == nil {
		opts.ErrOut = os.Stderr
	}
	return &logger{level: opts.Level, json: opts.JSON, out: opts.Out, errOut: opts.ErrOut, bindings: opts.Bindings}
}

// SilentLogger discards everything (tests).
func SilentLogger() Logger { return NewLogger(LoggerOptions{Level: LevelSilent}) }

func (l *logger) log(level LogLevel, msg string, fields map[string]any) {
	if level < l.level || l.level == LevelSilent {
		return
	}
	merged := make(map[string]any, len(l.bindings)+len(fields)+3)
	for k, v := range l.bindings {
		merged[k] = v
	}
	for k, v := range fields {
		merged[k] = v
	}
	merged["ts"] = time.Now().UTC().Format(time.RFC3339Nano)
	merged["level"] = level.String()
	merged["msg"] = msg

	w := l.out
	if level >= LevelError {
		w = l.errOut
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.json {
		if b, err := json.Marshal(merged); err == nil {
			fmt.Fprintf(w, "%s\n", b)
			return
		}
	}
	fmt.Fprintf(w, "%s %s %s %v\n", merged["ts"], level.String(), msg, fields)
}

func (l *logger) Debug(msg string, f map[string]any) { l.log(LevelDebug, msg, f) }
func (l *logger) Info(msg string, f map[string]any)  { l.log(LevelInfo, msg, f) }
func (l *logger) Warn(msg string, f map[string]any)  { l.log(LevelWarn, msg, f) }
func (l *logger) Error(msg string, f map[string]any) { l.log(LevelError, msg, f) }

func (l *logger) With(bindings map[string]any) Logger {
	merged := make(map[string]any, len(l.bindings)+len(bindings))
	for k, v := range l.bindings {
		merged[k] = v
	}
	for k, v := range bindings {
		merged[k] = v
	}
	return &logger{level: l.level, json: l.json, out: l.out, errOut: l.errOut, bindings: merged}
}

// NopLogger is a Logger that drops everything, for embedding in structs whose
// callers may not configure one.
type NopLogger struct{}

func (NopLogger) Debug(string, map[string]any) {}
func (NopLogger) Info(string, map[string]any)  {}
func (NopLogger) Warn(string, map[string]any)  {}
func (NopLogger) Error(string, map[string]any) {}
func (n NopLogger) With(map[string]any) Logger { return n }
