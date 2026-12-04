// Package config loads and validates a GatewayKit YAML config.
//
// Everything is checked once, at startup: after Parse returns, every default
// (global timeout, global rate limit, balance strategy, ...) has been filled in,
// so the rest of the gateway never has to ask "was this set?".
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Gateway Gateway `yaml:"gateway"`
	Routes  []Route `yaml:"routes"`
}

type Gateway struct {
	Port            int        `yaml:"port"`
	GlobalTimeout   Duration   `yaml:"global_timeout"`
	GlobalRateLimit *RateLimit `yaml:"global_rate_limit"`
}

// Route describes one routed path prefix. Optional feature blocks are pointers:
// nil means the route does not use that feature.
type Route struct {
	Path              string          `yaml:"path"`
	Methods           []string        `yaml:"methods"`
	StripPrefix       bool            `yaml:"strip_prefix"`
	Upstream          Upstream        `yaml:"upstream"`
	RateLimit         *RateLimit      `yaml:"rate_limit"`
	Retry             *Retry          `yaml:"retry"`
	HealthCheck       *HealthCheck    `yaml:"health_check"`
	RequestTransform  *Transform      `yaml:"request_transform"`
	ResponseTransform *Transform      `yaml:"response_transform"`
	Auth              *Auth           `yaml:"auth"`
	CircuitBreaker    *CircuitBreaker `yaml:"circuit_breaker"`
}

// Upstream is either a single url or a list of targets. After Parse, Targets
// always holds at least one target, so callers only deal with Targets.
type Upstream struct {
	URL     string   `yaml:"url"`
	Targets []Target `yaml:"targets"`
	Balance string   `yaml:"balance"`
	Timeout Duration `yaml:"timeout"`
}

type Target struct {
	URL    string   `yaml:"url"`
	Weight int      `yaml:"weight"`
	Parsed *url.URL `yaml:"-"`
}

type RateLimit struct {
	Requests int      `yaml:"requests"`
	Window   Duration `yaml:"window"`
	Strategy string   `yaml:"strategy"`
	Per      string   `yaml:"per"`
}

type Retry struct {
	Attempts     int      `yaml:"attempts"`
	Backoff      string   `yaml:"backoff"`
	InitialDelay Duration `yaml:"initial_delay"`
	On           []int    `yaml:"on"`
}

type HealthCheck struct {
	Path               string   `yaml:"path"`
	Interval           Duration `yaml:"interval"`
	UnhealthyThreshold int      `yaml:"unhealthy_threshold"`
}

type Transform struct {
	Headers *HeaderTransform `yaml:"headers"`
	Body    *BodyTransform   `yaml:"body"`
}

type HeaderTransform struct {
	Add    map[string]string `yaml:"add"`
	Remove []string          `yaml:"remove"`
}

type BodyTransform struct {
	Mapping  map[string]string `yaml:"mapping"`
	Envelope map[string]any    `yaml:"envelope"`
}

type Auth struct {
	Type   string   `yaml:"type"`
	Header string   `yaml:"header"`
	Keys   []string `yaml:"keys"`
}

type CircuitBreaker struct {
	Threshold int      `yaml:"threshold"`
	Window    Duration `yaml:"window"`
	Cooldown  Duration `yaml:"cooldown"`
}

// Duration is a time.Duration written in YAML as a string such as "30s".
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return fmt.Errorf("line %d: duration must be a string such as \"30s\"", n.Line)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("line %d: invalid duration %q (use a unit, e.g. \"500ms\" or \"30s\")", n.Line, s)
	}
	if v <= 0 {
		return fmt.Errorf("line %d: duration %q must be positive", n.Line, s)
	}
	d.Duration = v
	return nil
}

// Load reads and validates the config file at path.
func Load(file string) (*Config, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return cfg, nil
}

// Parse decodes YAML, applies defaults, and validates. Unknown fields are
// rejected so a typo such as "auht:" cannot silently disable a feature.
// All validation problems are reported together.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("config is empty")
		}
		return nil, fmt.Errorf("parse config: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err == nil {
		return nil, errors.New("config must contain only one YAML document")
	} else if err != io.EOF {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

var validMethods = map[string]bool{
	"GET": true, "HEAD": true, "POST": true, "PUT": true,
	"PATCH": true, "DELETE": true, "OPTIONS": true,
}

func (c *Config) normalize() error {
	var v validator
	g := &c.Gateway
	if g.Port == 0 {
		g.Port = 8080
	}
	if g.Port < 1 || g.Port > 65535 {
		v.add("gateway.port", "must be between 1 and 65535, got %d", g.Port)
	}
	if g.GlobalTimeout.Duration == 0 {
		g.GlobalTimeout.Duration = 30 * time.Second
	}
	if g.GlobalRateLimit != nil {
		normalizeRateLimit(&v, "gateway.global_rate_limit", g.GlobalRateLimit)
	}
	if len(c.Routes) == 0 {
		v.add("routes", "at least one route is required")
	}
	seen := map[string]bool{}
	for i := range c.Routes {
		r := &c.Routes[i]
		where := fmt.Sprintf("routes[%d]", i)
		r.normalize(&v, where, g)
		if seen[r.Path] {
			v.add(where+".path", "duplicate route path %q", r.Path)
		}
		seen[r.Path] = true
	}
	return v.err()
}

func (r *Route) normalize(v *validator, where string, g *Gateway) {
	clean := path.Clean(r.Path)
	switch {
	case !strings.HasPrefix(r.Path, "/"):
		v.add(where+".path", "must start with \"/\", got %q", r.Path)
	case strings.ContainsAny(r.Path, "?#%\\") || (r.Path != clean && r.Path != strings.TrimSuffix(clean, "/")+"/"):
		v.add(where+".path", "must be a clean path such as \"/api/users\", got %q", r.Path)
	default:
		r.Path = clean
	}

	if len(r.Methods) == 0 {
		v.add(where+".methods", "at least one method is required")
	}
	for j, m := range r.Methods {
		m = strings.ToUpper(strings.TrimSpace(m))
		r.Methods[j] = m
		if !validMethods[m] {
			v.add(fmt.Sprintf("%s.methods[%d]", where, j), "unsupported method %q", m)
		}
	}

	r.Upstream.normalize(v, where+".upstream", g.GlobalTimeout)

	// A route without its own rate_limit gets its own copy of the global one:
	// the default applies per route, it is not one bucket shared by all routes.
	if r.RateLimit != nil {
		normalizeRateLimit(v, where+".rate_limit", r.RateLimit)
	} else if g.GlobalRateLimit != nil {
		rl := *g.GlobalRateLimit
		r.RateLimit = &rl
	}

	if rt := r.Retry; rt != nil {
		if rt.Attempts < 1 {
			v.add(where+".retry.attempts", "must be at least 1")
		}
		if rt.Backoff == "" {
			rt.Backoff = "fixed"
		}
		if !oneOf(rt.Backoff, "fixed", "exponential") {
			v.add(where+".retry.backoff", "must be \"fixed\" or \"exponential\", got %q", rt.Backoff)
		}
		if rt.On == nil { // omitted: default; an explicit [] means "retry no statuses"
			rt.On = []int{502, 503, 504}
		}
		for _, code := range rt.On {
			if code < 400 || code > 599 {
				v.add(where+".retry.on", "status %d is not an error status (400-599)", code)
			}
		}
	}

	if hc := r.HealthCheck; hc != nil {
		if !strings.HasPrefix(hc.Path, "/") {
			v.add(where+".health_check.path", "must start with \"/\", got %q", hc.Path)
		}
		if hc.Interval.Duration == 0 {
			v.add(where+".health_check.interval", "is required")
		}
		if hc.UnhealthyThreshold == 0 {
			hc.UnhealthyThreshold = 3
		}
		if hc.UnhealthyThreshold < 1 {
			v.add(where+".health_check.unhealthy_threshold", "must be at least 1")
		}
	}

	if a := r.Auth; a != nil {
		if a.Type != "api_key" {
			v.add(where+".auth.type", "unsupported auth type %q (supported: \"api_key\")", a.Type)
		}
		switch {
		case strings.TrimSpace(a.Header) == "":
			v.add(where+".auth.header", "is required")
		case !headerName.MatchString(a.Header):
			v.add(where+".auth.header", "%q is not a valid HTTP header name", a.Header)
		case reservedHeaders[http.CanonicalHeaderKey(a.Header)]:
			// The gateway sets or strips these itself, so a key there could
			// never arrive intact.
			v.add(where+".auth.header", "%q is set by the gateway and cannot carry an API key", a.Header)
		}
		if len(a.Keys) == 0 {
			v.add(where+".auth.keys", "at least one key is required")
		}
		for j, k := range a.Keys {
			if k == "" {
				v.add(fmt.Sprintf("%s.auth.keys[%d]", where, j), "must not be empty")
			}
		}
	}

	if cb := r.CircuitBreaker; cb != nil {
		if cb.Threshold < 1 {
			v.add(where+".circuit_breaker.threshold", "must be at least 1")
		}
		if cb.Window.Duration == 0 {
			v.add(where+".circuit_breaker.window", "is required")
		}
		if cb.Cooldown.Duration == 0 {
			v.add(where+".circuit_breaker.cooldown", "is required")
		}
	}
}

func (u *Upstream) normalize(v *validator, where string, globalTimeout Duration) {
	switch {
	case u.URL != "" && len(u.Targets) > 0:
		v.add(where, "set either url or targets, not both")
	case u.URL != "":
		u.Targets = []Target{{URL: u.URL, Weight: 1}}
	case len(u.Targets) == 0:
		v.add(where, "url or targets is required")
	}
	for j := range u.Targets {
		t := &u.Targets[j]
		field := fmt.Sprintf("%s.targets[%d].url", where, j)
		if u.URL != "" {
			field = where + ".url"
		}
		if t.Weight == 0 {
			t.Weight = 1
		}
		if t.Weight < 0 {
			v.add(fmt.Sprintf("%s.targets[%d].weight", where, j), "must be positive, got %d", t.Weight)
		}
		parsed, err := url.Parse(t.URL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			v.add(field, "must be an absolute http(s) URL, got %q", t.URL)
			continue
		}
		if parsed.User != nil || strings.ContainsAny(t.URL, "?#") {
			v.add(field, "must not contain user info, a query, or a fragment")
			continue
		}
		if parsed.RawPath != "" {
			v.add(field, "must not contain a non-canonical escaped path")
			continue
		}
		t.Parsed = parsed
	}
	if u.Balance == "" {
		u.Balance = "round_robin"
	}
	if !oneOf(u.Balance, "round_robin", "weighted_round_robin") {
		v.add(where+".balance", "must be \"round_robin\" or \"weighted_round_robin\", got %q", u.Balance)
	}
	if u.Timeout.Duration == 0 {
		u.Timeout = globalTimeout
	}
}

func normalizeRateLimit(v *validator, where string, rl *RateLimit) {
	if rl.Requests < 1 {
		v.add(where+".requests", "must be at least 1")
	}
	if rl.Window.Duration == 0 {
		v.add(where+".window", "is required")
	}
	if rl.Strategy == "" {
		rl.Strategy = "fixed_window"
	}
	if !oneOf(rl.Strategy, "fixed_window", "sliding_window") {
		v.add(where+".strategy", "must be \"fixed_window\" or \"sliding_window\", got %q", rl.Strategy)
	}
	if rl.Per == "" {
		rl.Per = "ip"
	}
	if !oneOf(rl.Per, "ip", "global") {
		v.add(where+".per", "must be \"ip\" or \"global\", got %q", rl.Per)
	}
}

// headerName is an HTTP field name (RFC 9110 token).
var headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// reservedHeaders are set or removed by the gateway on every request.
var reservedHeaders = map[string]bool{
	"X-Request-Id": true, "X-Forwarded-For": true, "X-Forwarded-Host": true,
	"X-Forwarded-Proto": true, "Forwarded": true, "Connection": true,
	"Keep-Alive": true, "Proxy-Authorization": true, "Te": true,
	"Trailer": true, "Transfer-Encoding": true, "Upgrade": true, "Host": true,
}

func oneOf(s string, options ...string) bool {
	for _, o := range options {
		if s == o {
			return true
		}
	}
	return false
}

// validator collects every problem so the operator can fix them all at once.
type validator struct{ problems []string }

func (v *validator) add(field, format string, args ...any) {
	v.problems = append(v.problems, field+": "+fmt.Sprintf(format, args...))
}

func (v *validator) err() error {
	if len(v.problems) == 0 {
		return nil
	}
	return fmt.Errorf("invalid config:\n  - %s", strings.Join(v.problems, "\n  - "))
}
