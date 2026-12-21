package app

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultPort is epb_test_go's: rails 3000, java 3001, py 3002, js 3003,
	// ex 3004.
	DefaultPort = "3005"

	defaultIntakeURL   = "http://localhost:4001"
	defaultAppName     = "epb-test-go"
	defaultEnvironment = "development"
	// defaultMeshAppName is the repository name, per the hop-budget contract,
	// and not the hyphenated EPB_APP_NAME.
	defaultMeshAppName = "epb_test_go"
	localDatabase      = "epb_test_go_development"
)

// Config is everything the process reads from its environment. It is resolved
// once, at start-up, and a value that cannot be used is a refusal to boot:
// nothing here falls back to a guess.
type Config struct {
	Port string
	// IntakeURL is both the SDK's control-plane URL and its log-plane URL, as
	// in every sibling.
	IntakeURL    string
	ClientID     string
	ClientSecret string
	// AppName is what the SDK reports as `application`.
	AppName     string
	Environment string
	// CacheTTL is nil when EPB_CACHE_TTL is unset, which leaves the SDK's own
	// default in force; a pointer to zero disables caching.
	CacheTTL *time.Duration
	Version  string

	// MeshDownstreamURL is blank when the application is not part of a ring.
	MeshDownstreamURL string
	MeshAppName       string

	// DatabaseURL is a complete postgres:// URL, sslmode resolved.
	DatabaseURL string
}

// LoadConfig reads the configuration from getenv. revision supplies the
// version control revision the binary was built from, used only when
// GIT_COMMIT is unset.
//
// An empty variable is an unset variable. Compose passes `${VAR:-}` as an
// empty string when the operator set nothing, and treating that as a value
// would turn "forgot to set it" into "set it to nothing".
//
// Every problem is reported, not just the first: a boot that fails one
// variable at a time costs a deploy per variable.
func LoadConfig(getenv func(string) string, revision func() string) (Config, error) {
	get := func(name string) string { return strings.TrimSpace(getenv(name)) }
	orDefault := func(name, def string) string {
		if v := get(name); v != "" {
			return v
		}
		return def
	}

	var errs []error
	cfg := Config{
		Port:              orDefault("PORT", DefaultPort),
		IntakeURL:         orDefault("INTAKE_API_URL", defaultIntakeURL),
		ClientID:          get("EPB_CLIENT_ID"),
		ClientSecret:      get("EPB_CLIENT_SECRET"),
		AppName:           orDefault("EPB_APP_NAME", defaultAppName),
		Environment:       orDefault("APP_ENV", defaultEnvironment),
		MeshDownstreamURL: get("EPB_MESH_DOWNSTREAM_URL"),
		MeshAppName:       orDefault("EPB_MESH_APP_NAME", defaultMeshAppName),
	}

	// There is no seeded credential for this application, so there is no
	// literal to fall back to the way the siblings do for local development.
	// Booting without one would send every authorization to intake as an
	// unidentified caller, which fails later and far from the cause.
	if cfg.ClientID == "" {
		errs = append(errs, errors.New("EPB_CLIENT_ID is required (empty counts as unset)"))
	}
	if cfg.ClientSecret == "" {
		errs = append(errs, errors.New("EPB_CLIENT_SECRET is required (empty counts as unset)"))
	}
	if !validPort(cfg.Port) {
		errs = append(errs, errors.New("PORT must be a number from 1 to 65535"))
	}
	if !validHTTPURL(cfg.IntakeURL) {
		errs = append(errs, errors.New("INTAKE_API_URL must be an http:// or https:// URL with a host"))
	}
	// Blank is "not in a ring" and stays valid. A value that is set but not a
	// URL would otherwise boot clean and fail on the first hop with budget
	// left. Like every message here it never repeats the value, which may carry
	// userinfo.
	if cfg.MeshDownstreamURL != "" && !validHTTPURL(cfg.MeshDownstreamURL) {
		errs = append(errs, errors.New("EPB_MESH_DOWNSTREAM_URL must be an http:// or https:// URL with a host (blank means this application is not in a ring)"))
	}

	if raw := get("EPB_CACHE_TTL"); raw != "" {
		seconds, ok := wholeSeconds(raw)
		if !ok {
			errs = append(errs, errors.New("EPB_CACHE_TTL must be a whole number of seconds, 0 or more (0 disables the cache)"))
		} else {
			ttl := time.Duration(seconds) * time.Second
			cfg.CacheTTL = &ttl
		}
	}

	switch {
	case get("GIT_COMMIT") != "":
		cfg.Version = get("GIT_COMMIT")
	case revision != nil && revision() != "":
		cfg.Version = revision()
	default:
		cfg.Version = "0"
	}

	dsn, err := databaseURL(get)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.DatabaseURL = dsn

	if len(errs) > 0 {
		return Config{}, fmt.Errorf("invalid configuration: %w", errors.Join(errs...))
	}
	return cfg, nil
}

func validPort(s string) bool {
	n, ok := wholeSeconds(s) // same shape: digits only, no sign
	return ok && n >= 1 && n <= 65535
}

// wholeSeconds parses a base-10 non-negative integer, and nothing else:
// strconv alone would accept "+5" and "0x" forms under some bases.
func wholeSeconds(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}

func validHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// databaseURL resolves the connection string. The errors it returns never
// contain the value: a DATABASE_URL carries a password.
func databaseURL(get func(string) string) (string, error) {
	raw := get("DATABASE_URL")
	if raw == "" {
		return localDatabaseURL(get)
	}

	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		return "", errors.New("DATABASE_URL must be a postgres:// or postgresql:// URL with a host")
	}
	if _, set := u.Query()["sslmode"]; set {
		return u.String(), nil // the operator's explicit choice
	}

	// require encrypts without verifying the server certificate: the same
	// posture as the siblings' `rejectUnauthorized: false`, which is what the
	// managed Postgres these apps use presents.
	mode := "require"
	switch strings.ToLower(get("DATABASE_SSL")) {
	case "false", "0", "off", "disable":
		mode = "disable"
	}
	if u.RawQuery == "" {
		u.RawQuery = "sslmode=" + mode
	} else {
		u.RawQuery += "&sslmode=" + mode
	}
	return u.String(), nil
}

// localDatabaseURL is the development database: postgres/postgres on
// localhost, the repository convention, with no TLS.
func localDatabaseURL(get func(string) string) (string, error) {
	user, password, host, port := get("PGUSER"), get("PGPASSWORD"), get("PGHOST"), get("PGPORT")
	if user == "" {
		user = "postgres"
	}
	if password == "" {
		password = "postgres"
	}
	if host == "" {
		host = "localhost"
	}
	if port == "" {
		port = "5432"
	}
	if !validPort(port) {
		return "", errors.New("PGPORT must be a number from 1 to 65535")
	}
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, password),
		Host:     net.JoinHostPort(host, port),
		Path:     "/" + localDatabase,
		RawQuery: "sslmode=disable",
	}
	return u.String(), nil
}
