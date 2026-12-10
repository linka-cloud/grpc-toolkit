package zapcore

import (
	"context"

	"go.uber.org/zap/zapcore"

	"go.linka.cloud/grpc-toolkit/logger"
)

type Core struct {
	logger logger.Logger
}

func New(ctx context.Context) zapcore.Core {
	return &Core{
		logger: logger.C(ctx),
	}
}

func (c *Core) Enabled(level zapcore.Level) bool {
	return c.logger.Logger().IsLevelEnabled(toLoggerLevel(level))
}

func (c *Core) With(fields []zapcore.Field) zapcore.Core {
	enc := zapcore.NewMapObjectEncoder()
	for _, f := range fields {
		f.AddTo(enc)
	}
	var kvs []any
	for k, v := range enc.Fields {
		kvs = append(kvs, k, v)
	}
	return &Core{logger: c.logger.WithFields(kvs...)}
}

func (c *Core) Check(e zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(e.Level) {
		return ce.AddCore(e, c)
	}
	return ce
}

func (c *Core) Write(e zapcore.Entry, fields []zapcore.Field) error {
	enc := zapcore.NewMapObjectEncoder()
	for _, f := range fields {
		f.AddTo(enc)
	}
	var kvs []any
	for k, v := range enc.Fields {
		kvs = append(kvs, k, v)
	}
	l := c.logger.WithFields(kvs...)
	switch toLoggerLevel(e.Level) {
	case logger.PanicLevel:
		l.Panic(e.Message)
	case logger.FatalLevel:
		l.Fatal(e.Message)
	case logger.ErrorLevel:
		l.Error(e.Message)
	case logger.WarnLevel:
		l.Warn(e.Message)
	case logger.InfoLevel:
		l.Info(e.Message)
	case logger.DebugLevel:
		l.Debug(e.Message)
	case logger.TraceLevel:
		l.Trace(e.Message)
	}
	return nil
}

func (c *Core) Sync() error {
	return nil
}

func toLoggerLevel(level zapcore.Level) logger.Level {
	switch level {
	case zapcore.DebugLevel:
		return logger.DebugLevel
	case zapcore.InfoLevel:
		return logger.InfoLevel
	case zapcore.WarnLevel:
		return logger.WarnLevel
	case zapcore.ErrorLevel:
		return logger.ErrorLevel
	case zapcore.FatalLevel:
		return logger.FatalLevel
	case zapcore.DPanicLevel, zapcore.PanicLevel:
		return logger.PanicLevel
	default:
		return logger.TraceLevel
	}
}
