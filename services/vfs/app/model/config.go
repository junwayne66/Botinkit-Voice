package model

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

type observation struct {
	State string `json:"state"`
	At    int64  `json:"at_ms,omitempty"`
}

type Client struct {
	stages    map[string]Stage
	keys      map[string]string
	http      *http.Client
	invalid   map[string]string
	configErr error
	mu        sync.Mutex
	states    map[string]observation
	flights   map[probeKey]*flight
}

func Decode(r io.Reader) (Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF || len(cfg.Stages) != 3 {
		return Config{}, errors.New("invalid model configuration")
	}
	for _, k := range stageNames {
		if _, ok := cfg.Stages[k]; !ok {
			return Config{}, errors.New("missing model stage")
		}
	}
	return cfg, nil
}

// Legacy reads only explicit environment settings and an operator-supplied key.
// Never switch sources or endpoints after a failed request.
func Legacy(base string, names map[string]string, key string) *Client {
	cfg := Config{Stages: make(map[string]Stage)}
	parsed, _ := url.Parse(base)
	protocol := ""
	if parsed != nil {
		protocol = parsed.Scheme
	}
	for _, k := range stageNames {
		cfg.Stages[k] = Stage{URL: base, Model: names[k], Protocol: protocol, Probe: "catalog", TimeoutMS: 25000, KeyEnv: "VFS_LEGACY_KEY", Board: k == "llm"}
	}
	return newClient(cfg, nil, func(string) string { return key })
}

func New(cfg Config, client *http.Client) *Client {
	return newClient(cfg, client, os.Getenv)
}

// NewWithGatewayKey binds only the explicit shared gateway reference to a mounted
// secret. Missing mounts never fall back to a similarly named environment value.
func NewWithGatewayKey(cfg Config, key string) *Client {
	return newClient(cfg, nil, func(name string) string {
		if name == "VFS_CASCADE_KEY" {
			return key
		}
		return os.Getenv(name)
	})
}

func newClient(cfg Config, client *http.Client, lookup func(string) string) *Client {
	if client == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil
		tr.MaxIdleConnsPerHost = 8
		tr.MaxConnsPerHost = 32
		tr.DialContext = (&net.Dialer{Timeout: 4 * time.Second, KeepAlive: 30 * time.Second}).DialContext
		client = &http.Client{Transport: tr}
	}
	// Redirects would change the credential or data destination.
	hc := &http.Client{Transport: client.Transport, Timeout: client.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	c := &Client{http: hc, stages: map[string]Stage{}, keys: map[string]string{}, invalid: map[string]string{}, states: map[string]observation{}, flights: map[probeKey]*flight{}}
	for _, k := range stageNames {
		s := cfg.Stages[k]
		c.states[k] = observation{State: "unknown"}
		if !validStage(s) || s.RollingMS != 0 && (k != "asr" || s.RollingMS < 800 || s.RollingMS > 4000 || s.RollingMS%20 != 0) {
			c.invalid[k] = "configuration_missing"
		} else if key := strings.TrimSpace(lookup(s.KeyEnv)); key == "" || strings.ContainsAny(key, "\r\n") {
			c.invalid[k] = "credential_missing"
		} else {
			s.URL = strings.TrimRight(s.URL, "/") + "/"
			c.stages[k] = s
			c.keys[k] = key
		}
		if c.invalid[k] != "" {
			c.observed(k, c.invalid[k])
			if c.configErr == nil {
				c.configErr = fail(k, c.invalid[k])
			}
		}
	}
	return c
}

var envName = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*$")

func validStage(s Stage) bool {
	u, err := url.Parse(s.URL)
	if err != nil || u.Hostname() == "" || u.Scheme != s.Protocol || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return false
	}
	if s.Protocol != "https" {
		ip := net.ParseIP(u.Hostname())
		if s.Protocol != "http" || (!ip.IsPrivate() && !ip.IsLoopback()) {
			return false
		}
	}
	return strings.TrimSpace(s.Model) != "" && envName.MatchString(s.KeyEnv) && s.TimeoutMS > 0 && s.TimeoutMS <= 120000 && (s.Probe == "catalog" || s.Probe == "request")
}
func (c *Client) BoardEnabled() bool { return c.stages["llm"].Board }
func (c *Client) RollingMS() int     { return c.stages["asr"].RollingMS }

func (c *Client) observed(stage, state string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.states[stage] = observation{State: state, At: time.Now().UnixMilli()}
}

func (c *Client) Status() (bool, any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	copyStates := make(map[string]observation, len(c.states))
	for k, v := range c.states {
		copyStates[k] = v
	}
	return len(c.invalid) == 0, copyStates
}
