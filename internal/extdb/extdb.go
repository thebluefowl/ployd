// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package extdb holds the rules for external databases (WP-23, main.md
// "External databases"): which URLs each engine accepts, what of a
// connection may be shown (never the password, the query or the token),
// the runtime variables a link injects, and the reachability test that
// ployd-operator runs from a short-lived pod in the team namespace.
//
// A team registers a connection once; linking it to a project in a scope
// (production, preview or branch:<name>) puts its URL into that scope's
// environments as a runtime variable at their next deploy. Ployd never
// creates or migrates a database.
package extdb

import (
	"errors"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Engines.
const (
	Postgres  = "postgres"
	MySQL     = "mysql"
	MongoDB   = "mongodb"
	Redis     = "redis"
	RedisREST = "redis_rest"
	URL       = "url"
)

// Engines lists every engine, in the contract's order.
var Engines = []string{Postgres, MySQL, MongoDB, Redis, RedisREST, URL}

// TLS modes.
const (
	TLSDisable    = "disable"
	TLSRequire    = "require"
	TLSVerifyFull = "verify-full"
)

// MaxSecret bounds a URL or a token.
const MaxSecret = 4096

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,50}[a-z0-9])?$`)

// ValidName reports whether name is a valid connection name.
func ValidName(name string) bool { return nameRE.MatchString(name) }

var envKeyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidEnvVarName reports whether name is a valid variable name for a link
// (PLOYD_ is reserved, as for env vars).
func ValidEnvVarName(name string) bool {
	return envKeyRE.MatchString(name) && !strings.HasPrefix(strings.ToUpper(name), "PLOYD_")
}

// ValidEngine reports whether e is an engine.
func ValidEngine(e string) bool {
	for _, x := range Engines {
		if x == e {
			return true
		}
	}
	return false
}

// ValidTLSMode reports whether m is a TLS mode.
func ValidTLSMode(m string) bool { return m == TLSDisable || m == TLSRequire || m == TLSVerifyFull }

// schemes per engine; url accepts any scheme with a host.
var schemes = map[string][]string{
	Postgres:  {"postgres", "postgresql"},
	MySQL:     {"mysql"},
	MongoDB:   {"mongodb", "mongodb+srv"},
	Redis:     {"redis", "rediss"},
	RedisREST: {"https"},
}

// defaultPorts by scheme.
var defaultPorts = map[string]int{
	"postgres": 5432, "postgresql": 5432, "mysql": 3306, "mongodb": 27017,
	"redis": 6379, "rediss": 6379, "https": 443, "http": 80,
}

// ErrInvalid is wrapped by every Validate error. The messages never quote
// the URL, which holds a password.
var ErrInvalid = errors.New("invalid connection")

func invalid(msg string) error { return &validationError{msg} }

type validationError struct{ msg string }

func (e *validationError) Error() string { return e.msg }
func (e *validationError) Unwrap() error { return ErrInvalid }

// parse reads raw without ever returning url.Parse's error (it quotes the
// URL, password included).
func parse(raw string) (*url.URL, error) {
	if strings.ContainsAny(raw, " \t\r\n") {
		return nil, invalid("the URL must not contain spaces or line breaks")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return nil, invalid("the URL cannot be parsed: write it as scheme://user:password@host:port/database")
	}
	return u, nil
}

// Validate checks a connection's engine, URL, token and TLS mode.
func Validate(engine, rawURL, token, tlsMode string) error {
	if !ValidEngine(engine) {
		return invalid("engine must be one of " + strings.Join(Engines, ", "))
	}
	if !ValidTLSMode(tlsMode) {
		return invalid("tlsMode must be disable, require or verify-full")
	}
	if rawURL == "" {
		return invalid("url is required")
	}
	if len(rawURL) > MaxSecret || len(token) > MaxSecret {
		return invalid("url and token are at most 4096 characters")
	}
	u, err := parse(rawURL)
	if err != nil {
		return err
	}
	scheme := strings.ToLower(u.Scheme)
	if allowed, ok := schemes[engine]; ok && !contains(allowed, scheme) {
		return invalid("a " + engine + " URL starts with " + strings.Join(allowed, ":// or ") + "://")
	}
	if u.Host == "" {
		return invalid("the URL has no host")
	}
	if _, err := Hosts(engine, rawURL); err != nil {
		return err
	}
	switch engine {
	case RedisREST:
		if token == "" {
			return invalid("a redis_rest connection needs its token")
		}
		if u.User != nil {
			return invalid("a redis_rest URL carries no credentials: give the token separately")
		}
		if tlsMode == TLSDisable {
			return invalid("a redis_rest connection is https: tlsMode cannot be disable")
		}
	default:
		if token != "" {
			return invalid("only redis_rest connections take a token")
		}
	}
	if engine == Redis && tlsMode != TLSDisable && scheme == "redis" {
		return invalid("redis:// is plaintext: use rediss:// for TLS, or set tlsMode to disable")
	}
	if engine == MongoDB && scheme == "mongodb+srv" && strings.Contains(u.Host, ":") {
		return invalid("a mongodb+srv URL names one host without a port")
	}
	return nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// Hosts returns the host:port pairs of a URL (several for a multi-host
// URL such as mongodb://a:27017,b:27017; the SRV name for mongodb+srv,
// without a port).
func Hosts(engine, rawURL string) ([]string, error) {
	u, err := parse(rawURL)
	if err != nil {
		return nil, err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "mongodb+srv" {
		return []string{u.Hostname()}, nil
	}
	var out []string
	for _, h := range strings.Split(u.Host, ",") {
		host, port := h, ""
		if i := strings.LastIndex(h, ":"); i >= 0 && !strings.HasSuffix(h, "]") {
			host, port = h[:i], h[i+1:]
		}
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
		if host == "" {
			return nil, invalid("the URL has an empty host")
		}
		if port == "" {
			p, ok := defaultPorts[scheme]
			if !ok {
				return nil, invalid("the URL has no port and " + scheme + " has no default port")
			}
			port = strconv.Itoa(p)
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return nil, invalid("the URL's port is not a number between 1 and 65535")
		}
		out = append(out, net.JoinHostPort(host, port))
	}
	if len(out) > 16 {
		return nil, invalid("the URL names more than 16 hosts")
	}
	return out, nil
}

// Description is what of a connection may be shown.
type Description struct {
	Host        string // host:port, comma-separated for several
	Database    string
	Username    string
	RedactedURL string // scheme://user@host/path: no password, no query
}

// Describe returns what of rawURL may be shown. It never includes the
// password, the query string or the fragment.
func Describe(rawURL string) Description {
	u, err := parse(rawURL)
	if err != nil {
		return Description{}
	}
	d := Description{Host: u.Host, Database: strings.TrimPrefix(u.Path, "/")}
	if u.User != nil {
		d.Username = u.User.Username()
	}
	r := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}
	if d.Username != "" {
		r.User = url.User(d.Username)
	}
	d.RedactedURL = r.String()
	return d
}

// DefaultEnvVar is the variable a link injects when it names none.
func DefaultEnvVar(engine string) string {
	switch engine {
	case MongoDB:
		return "MONGODB_URI"
	case Redis:
		return "REDIS_URL"
	case RedisREST:
		return "UPSTASH_REDIS_REST_URL"
	}
	return "DATABASE_URL"
}

// TokenEnvVar is the variable carrying a redis_rest link's token:
// envVarName with its _URL suffix replaced by _TOKEN, else with _TOKEN
// appended.
func TokenEnvVar(envVarName string) string {
	if base, ok := strings.CutSuffix(envVarName, "_URL"); ok {
		return base + "_TOKEN"
	}
	return envVarName + "_TOKEN"
}

// VarNames lists the variables a link of engine named envVarName sets.
func VarNames(engine, envVarName string) []string {
	if engine == RedisREST {
		return []string{envVarName, TokenEnvVar(envVarName)}
	}
	return []string{envVarName}
}

// Values returns the runtime variables a link sets: the URL (for postgres
// with sslmode=<tlsMode> added when the URL sets none) and, for
// redis_rest, the token.
func Values(engine, tlsMode, envVarName, rawURL, token string) map[string]string {
	out := map[string]string{envVarName: injectedURL(engine, tlsMode, rawURL)}
	if engine == RedisREST {
		out[TokenEnvVar(envVarName)] = token
	}
	return out
}

func injectedURL(engine, tlsMode, rawURL string) string {
	if engine != Postgres || tlsMode == "" {
		return rawURL
	}
	u, err := parse(rawURL)
	if err != nil {
		return rawURL
	}
	if _, set := u.Query()["sslmode"]; set {
		return rawURL
	}
	sep := "?"
	if strings.Contains(rawURL, "?") {
		sep = "&"
	}
	if i := strings.Index(rawURL, "#"); i >= 0 {
		return rawURL[:i] + sep + "sslmode=" + tlsMode + rawURL[i:]
	}
	return rawURL + sep + "sslmode=" + tlsMode
}
