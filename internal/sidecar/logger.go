package sidecar

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

// LogFields holds structured non-secret metadata for stderr JSON logs.
type LogFields struct {
	Event       string
	RequestID   string
	AccountKey  string
	ChannelCode string
	Error       string
}

type logEntry struct {
	TS          string `json:"ts"`
	Level       string `json:"level"`
	Event       string `json:"event"`
	RequestID   string `json:"request_id,omitempty"`
	AccountKey  string `json:"account_key,omitempty"`
	ChannelCode string `json:"channel_code,omitempty"`
	Msg         string `json:"msg"`
	Error       string `json:"error,omitempty"`
}

var logWriteMu sync.Mutex

// WriteJSONLog writes one structured JSON line to stderr, never logging sensitive payloads.
func WriteJSONLog(level, msg string, f LogFields) {
	entry := logEntry{
		TS:          time.Now().UTC().Format(time.RFC3339Nano),
		Level:       strings.ToLower(strings.TrimSpace(level)),
		Event:       strings.TrimSpace(f.Event),
		RequestID:   strings.TrimSpace(f.RequestID),
		AccountKey:  strings.TrimSpace(f.AccountKey),
		ChannelCode: strings.TrimSpace(f.ChannelCode),
		Msg:         msg,
		Error:       strings.TrimSpace(f.Error),
	}
	if entry.Level == "" {
		entry.Level = "info"
	}
	if entry.Event == "" {
		entry.Event = "sidecar"
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return
	}
	logWriteMu.Lock()
	_, _ = os.Stderr.Write(append(raw, '\n'))
	logWriteMu.Unlock()
}

// ConfigureLogrus routes upstream CLIProxyAPI logrus entries through the sidecar's
// scrubbed stderr JSON line formatter.
func ConfigureLogrus() {
	log.SetOutput(io.Discard)
	log.SetFormatter(&scrubbedJSONFormatter{})
	log.SetLevel(log.InfoLevel)
	log.AddHook(&stderrJSONHook{})
}

type scrubbedJSONFormatter struct{}

func (f *scrubbedJSONFormatter) Format(_ *log.Entry) ([]byte, error) {
	return nil, nil
}

type stderrJSONHook struct{}

func (h *stderrJSONHook) Levels() []log.Level {
	return []log.Level{log.PanicLevel, log.FatalLevel, log.ErrorLevel, log.WarnLevel, log.InfoLevel}
}

func (h *stderrJSONHook) Fire(e *log.Entry) error {
	if e == nil {
		return nil
	}
	f := LogFields{Event: "upstream_runtime"}
	if v, ok := e.Data["event"]; ok {
		f.Event = fmt.Sprint(v)
	}
	if v, ok := e.Data["request_id"]; ok {
		f.RequestID = fmt.Sprint(v)
	}
	if v, ok := e.Data["account_key"]; ok {
		f.AccountKey = fmt.Sprint(v)
	}
	if v, ok := e.Data["channel_code"]; ok {
		f.ChannelCode = fmt.Sprint(v)
	}
	if errVal, ok := e.Data[log.ErrorKey]; ok && errVal != nil {
		f.Error = fmt.Sprint(errVal)
	}
	WriteJSONLog(e.Level.String(), e.Message, f)
	return nil
}
