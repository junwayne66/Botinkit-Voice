// Package model is the outbound model client. It has no session or device state.
package model

import (
	"context"
	"errors"
)

type Message struct {
	TurnID  string `json:"-"` // Only used to place delayed render evidence in the local history.
	Role    string `json:"role"`
	Content string `json:"content"`
}

type Request struct {
	desktop *desktopLink
	PCM     []byte
	History []Message
	ID      string
	Voice   string
	Board   bool
}

type Result struct {
	Text, Answer string
	Audio        []byte
	Metrics      map[string]any
}

type Publish func(kind string, fields map[string]any) error

type Provider interface {
	BeforeCall(context.Context) error
	Generate(context.Context, Request, Publish) (Result, error)
}

// A split cascade allows the session to withhold a reply until the ASR
// candidate has been judged a real turn. A preview must only call Transcribe.
type SplitProvider interface {
	Provider
	Transcribe(context.Context, Request) (Transcript, error)
	Respond(context.Context, Request, Transcript, Publish) (Result, error)
	RollingMS() int
}

type Transcript struct {
	Text string
	// A completed alternate reading for speech only. Never a partial or a tool argument.
	Alternative string `json:"-"`
	Metrics     map[string]any
}

// Only bounded, local reason codes cross the protocol boundary.
type failure struct{ stage, code string }

func (f *failure) Error() string    { return f.stage + ": " + f.code }
func fail(stage, code string) error { return &failure{stage, code} }
func Failure(err error) (string, string) {
	var e *failure
	switch {
	case errors.As(err, &e):
		return e.stage, e.code
	case errors.Is(err, context.Canceled):
		return "model", "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "model", "timeout"
	default:
		return "model", "stage_failed"
	}
}

func Status(p Provider) (bool, any) {
	if provider, ok := p.(interface{ Status() (bool, any) }); ok {
		return provider.Status()
	}
	return true, map[string]string{"state": "unknown"}
}

type Config struct {
	Stages map[string]Stage `yaml:"stages"`
}
type Stage struct {
	URL       string `yaml:"url"`
	Model     string `yaml:"model"`
	KeyEnv    string `yaml:"key_env"`
	Protocol  string `yaml:"protocol"`
	Probe     string `yaml:"probe"`
	TimeoutMS int    `yaml:"timeout_ms"`
	Board     bool   `yaml:"board,omitempty"`
	RollingMS int    `yaml:"rolling_ms,omitempty"`
}

var stageNames = [...]string{"asr", "llm", "tts"}
