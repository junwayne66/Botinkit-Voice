package model

import (
	"errors"
	"net/netip"
	"net/url"
)

type captionClient struct {
	*Client
	asr LiveASR
}

func (c *captionClient) CaptionASR() LiveASR { return c.asr }

// WithCaptions keeps the existing response stages and their probe policies.
// The new client has no route or credentials for the displaced ASR stage.
func (c *Client) WithCaptions(a LiveASR) (SplitProvider, error) {
	valid := func(raw, scheme, path string) bool {
		if !liveEndpoint(raw, scheme, path) {
			return false
		}
		u, _ := url.Parse(raw)
		addr, err := netip.ParseAddrPort(u.Host)
		return err == nil && addr.Port() != 0
	}
	if !valid(a.ZipURL, "ws", "/v1/audio/stream") ||
		a.CorrectURL != "" && !valid(a.CorrectURL, "http", "/v1/audio/transcriptions") {
		return nil, errors.New("invalid loopback caption endpoint")
	}
	next := &Client{
		http: c.http, stages: map[string]Stage{}, keys: map[string]string{},
		invalid: map[string]string{}, flights: map[probeKey]*flight{},
		states: map[string]observation{"asr": {State: "unknown"}},
	}
	for _, stage := range []string{"llm", "tts"} {
		if code := c.invalid[stage]; code != "" {
			next.invalid[stage] = code
			next.observed(stage, code)
			if next.configErr == nil {
				next.configErr = fail(stage, code)
			}
			continue
		}
		next.stages[stage] = c.stages[stage]
		next.keys[stage] = c.keys[stage]
		next.states[stage] = observation{State: "unknown"}
	}
	return &captionClient{Client: next, asr: a}, nil
}
