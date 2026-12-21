package app

import (
	"strings"
	"testing"
	"time"
)

// env builds a getenv from a map, so no test reads the real environment.
func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func noRevision() string { return "" }

var creds = map[string]string{"EPB_CLIENT_ID": "id-1", "EPB_CLIENT_SECRET": "secret-1"}

func with(extra map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range creds {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func TestDefaultsMatchTheSiblings(t *testing.T) {
	cfg, err := LoadConfig(env(creds), noRevision)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"Port": "3005", "IntakeURL": "http://localhost:4001", "AppName": "epb-test-go",
		"Environment": "development", "MeshAppName": "epb_test_go", "MeshDownstreamURL": "",
		"Version": "0",
	}
	got := map[string]string{
		"Port": cfg.Port, "IntakeURL": cfg.IntakeURL, "AppName": cfg.AppName,
		"Environment": cfg.Environment, "MeshAppName": cfg.MeshAppName, "MeshDownstreamURL": cfg.MeshDownstreamURL,
		"Version": cfg.Version,
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %q, want %q", k, got[k], w)
		}
	}
	if cfg.ClientID != "id-1" || cfg.ClientSecret != "secret-1" {
		t.Errorf("credentials = %q / %q", cfg.ClientID, cfg.ClientSecret)
	}
	if cfg.CacheTTL != nil {
		t.Errorf("CacheTTL = %v, want nil so the SDK default applies", *cfg.CacheTTL)
	}
}

func TestEveryVariableIsHonoured(t *testing.T) {
	cfg, err := LoadConfig(env(with(map[string]string{
		"PORT": "4010", "INTAKE_API_URL": "https://intake.example.test", "EPB_APP_NAME": "go-app",
		"APP_ENV": "staging", "EPB_CACHE_TTL": "45", "GIT_COMMIT": "abc123",
		"EPB_MESH_DOWNSTREAM_URL": "http://epb-test-ex:3004", "EPB_MESH_APP_NAME": "epb_test_go_b",
	})), noRevision)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != "4010" || cfg.IntakeURL != "https://intake.example.test" || cfg.AppName != "go-app" ||
		cfg.Environment != "staging" || cfg.Version != "abc123" ||
		cfg.MeshDownstreamURL != "http://epb-test-ex:3004" || cfg.MeshAppName != "epb_test_go_b" {
		t.Errorf("config = %+v", cfg)
	}
	if cfg.CacheTTL == nil || *cfg.CacheTTL != 45*time.Second {
		t.Errorf("CacheTTL = %v, want 45s", cfg.CacheTTL)
	}
}

// The siblings fall back to a hardcoded local-dev credential when the
// variable is empty. No Go credential is seeded, so there is nothing true to
// fall back to; an empty value (which compose passes for an unset variable)
// is a refusal that names the variable, not a guess.
func TestACredentialThatIsMissingOrEmptyRefusesToBoot(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want []string
	}{
		{"both unset", map[string]string{}, []string{"EPB_CLIENT_ID", "EPB_CLIENT_SECRET"}},
		{"both empty, as compose passes them", map[string]string{"EPB_CLIENT_ID": "", "EPB_CLIENT_SECRET": ""}, []string{"EPB_CLIENT_ID", "EPB_CLIENT_SECRET"}},
		{"id only", map[string]string{"EPB_CLIENT_ID": "x"}, []string{"EPB_CLIENT_SECRET"}},
		{"secret only", map[string]string{"EPB_CLIENT_SECRET": "x"}, []string{"EPB_CLIENT_ID"}},
		{"whitespace is missing", map[string]string{"EPB_CLIENT_ID": "  ", "EPB_CLIENT_SECRET": "\t"}, []string{"EPB_CLIENT_ID", "EPB_CLIENT_SECRET"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadConfig(env(tc.env), noRevision)
			if err == nil {
				t.Fatal("booted without credentials")
			}
			for _, name := range tc.want {
				if !strings.Contains(err.Error(), name) {
					t.Errorf("error %q does not name %s", err, name)
				}
			}
		})
	}
}

func TestEverythingWrongIsReportedAtOnce(t *testing.T) {
	_, err := LoadConfig(env(map[string]string{
		"PORT": "x", "EPB_CACHE_TTL": "-1", "INTAKE_API_URL": "ftp://h", "EPB_MESH_DOWNSTREAM_URL": "ftp://h",
	}), noRevision)
	if err == nil {
		t.Fatal("no error")
	}
	for _, name := range []string{
		"EPB_CLIENT_ID", "EPB_CLIENT_SECRET", "PORT", "EPB_CACHE_TTL", "INTAKE_API_URL", "EPB_MESH_DOWNSTREAM_URL",
	} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name %s", err, name)
		}
	}
}

func TestACacheTTLIsWholeNonNegativeSeconds(t *testing.T) {
	cfg, err := LoadConfig(env(with(map[string]string{"EPB_CACHE_TTL": "0"})), noRevision)
	if err != nil || cfg.CacheTTL == nil || *cfg.CacheTTL != 0 {
		t.Fatalf("0 must be honoured (it disables the cache): ttl=%v err=%v", cfg.CacheTTL, err)
	}
	for _, bad := range []string{"-1", "abc", "1.5", "1e3", "5s", "+5"} {
		t.Run(bad, func(t *testing.T) {
			_, err := LoadConfig(env(with(map[string]string{"EPB_CACHE_TTL": bad})), noRevision)
			if err == nil || !strings.Contains(err.Error(), "EPB_CACHE_TTL") {
				t.Errorf("EPB_CACHE_TTL=%q: err = %v, want a refusal naming the variable", bad, err)
			}
		})
	}
	// An empty value is "unset": compose passes one when the variable is not.
	cfg, err = LoadConfig(env(with(map[string]string{"EPB_CACHE_TTL": ""})), noRevision)
	if err != nil || cfg.CacheTTL != nil {
		t.Errorf("empty EPB_CACHE_TTL: ttl=%v err=%v, want unset", cfg.CacheTTL, err)
	}
}

func TestAnInvalidPortIsRefused(t *testing.T) {
	for _, bad := range []string{"abc", "0", "-1", "65536", "30 05", "3005.5"} {
		t.Run(bad, func(t *testing.T) {
			_, err := LoadConfig(env(with(map[string]string{"PORT": bad})), noRevision)
			if err == nil || !strings.Contains(err.Error(), "PORT") {
				t.Errorf("PORT=%q: err = %v", bad, err)
			}
		})
	}
	cfg, err := LoadConfig(env(with(map[string]string{"PORT": ""})), noRevision)
	if err != nil || cfg.Port != "3005" {
		t.Errorf("empty PORT: %q, %v; want the default", cfg.Port, err)
	}
}

func TestAnIntakeURLThatIsNotAnHTTPURLIsRefused(t *testing.T) {
	for _, bad := range []string{"ftp://intake", "intake:4001", "http://", "://x", "not a url"} {
		t.Run(bad, func(t *testing.T) {
			_, err := LoadConfig(env(with(map[string]string{"INTAKE_API_URL": bad})), noRevision)
			if err == nil || !strings.Contains(err.Error(), "INTAKE_API_URL") {
				t.Errorf("INTAKE_API_URL=%q: err = %v", bad, err)
			}
		})
	}
}

// A mistyped downstream otherwise boots clean and fails on the first hop that
// has budget left, far from the cause; the mesh relay would only say so then.
func TestAMeshDownstreamThatIsNotAnHTTPURLIsRefused(t *testing.T) {
	for _, bad := range []string{
		"ftp://epb-test-ex:3004", "epb-test-ex:3004", "localhost:3004", "//epb-test-ex:3004",
		"http://", "https:///path", "://x", "not a url",
	} {
		t.Run(bad, func(t *testing.T) {
			_, err := LoadConfig(env(with(map[string]string{"EPB_MESH_DOWNSTREAM_URL": bad})), noRevision)
			if err == nil || !strings.Contains(err.Error(), "EPB_MESH_DOWNSTREAM_URL") {
				t.Errorf("EPB_MESH_DOWNSTREAM_URL=%q: err = %v, want a refusal naming the variable", bad, err)
			}
		})
	}
}

func TestAMeshDownstreamThatIsAnHTTPURLIsAccepted(t *testing.T) {
	for _, good := range []string{
		"http://epb-test-ex:3004", "https://epb-test-ex.example.com", "http://10.0.0.7:3004/", "http://epb-test-ex:3004/base",
	} {
		t.Run(good, func(t *testing.T) {
			cfg, err := LoadConfig(env(with(map[string]string{"EPB_MESH_DOWNSTREAM_URL": good})), noRevision)
			if err != nil || cfg.MeshDownstreamURL != good {
				t.Errorf("EPB_MESH_DOWNSTREAM_URL=%q: got %q, err %v; want it kept as given", good, cfg.MeshDownstreamURL, err)
			}
		})
	}
}

// Not being in a ring is not a mistake, and compose passes an empty string for
// a variable nobody set.
func TestAnEmptyMeshDownstreamMeansNotInARing(t *testing.T) {
	for _, blank := range []string{"", "   "} {
		cfg, err := LoadConfig(env(with(map[string]string{"EPB_MESH_DOWNSTREAM_URL": blank})), noRevision)
		if err != nil || cfg.MeshDownstreamURL != "" {
			t.Errorf("EPB_MESH_DOWNSTREAM_URL=%q: got %q, err %v; want unset and no error", blank, cfg.MeshDownstreamURL, err)
		}
	}
}

// A downstream URL can carry userinfo, so the refusal names the variable and
// never repeats the value.
func TestARefusedMeshDownstreamIsNotEchoed(t *testing.T) {
	_, err := LoadConfig(env(with(map[string]string{"EPB_MESH_DOWNSTREAM_URL": "ftp://ring:s3cret-token@epb-test-ex"})), noRevision)
	if err == nil {
		t.Fatal("no error")
	}
	if strings.Contains(err.Error(), "s3cret-token") || strings.Contains(err.Error(), "epb-test-ex") {
		t.Errorf("the refusal repeated the value: %v", err)
	}
}

func TestTheVersionIsGitCommitThenTheBuildRevisionThenZero(t *testing.T) {
	for _, tc := range []struct {
		name     string
		commit   string
		revision string
		want     string
	}{
		{"GIT_COMMIT wins", "env-sha", "vcs-sha", "env-sha"},
		{"the build revision when GIT_COMMIT is empty", "", "vcs-sha", "vcs-sha"},
		{"zero when there is neither", "", "", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadConfig(env(with(map[string]string{"GIT_COMMIT": tc.commit})), func() string { return tc.revision })
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Version != tc.want {
				t.Errorf("Version = %q, want %q", cfg.Version, tc.want)
			}
		})
	}
}

func TestDatabaseURL(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			"no DATABASE_URL: the local development database, no TLS",
			map[string]string{},
			"postgres://postgres:postgres@localhost:5432/epb_test_go_development?sslmode=disable",
		},
		{
			"local PG* overrides, escaped",
			map[string]string{"PGUSER": "me", "PGPASSWORD": "p@ss/w:rd", "PGHOST": "db.local", "PGPORT": "5433"},
			"postgres://me:p%40ss%2Fw%3Ard@db.local:5433/epb_test_go_development?sslmode=disable",
		},
		{
			"DATABASE_URL without sslmode defaults to require, as the siblings' TLS does",
			map[string]string{"DATABASE_URL": "postgres://u:p@rds.example:5432/epb_test_go_staging"},
			"postgres://u:p@rds.example:5432/epb_test_go_staging?sslmode=require",
		},
		{
			"an explicit sslmode is the operator's",
			map[string]string{"DATABASE_URL": "postgres://u:p@h/d?sslmode=verify-full"},
			"postgres://u:p@h/d?sslmode=verify-full",
		},
		{
			"other query parameters survive",
			map[string]string{"DATABASE_URL": "postgresql://u:p@h/d?connect_timeout=5"},
			"postgresql://u:p@h/d?connect_timeout=5&sslmode=require",
		},
		{
			"DATABASE_SSL=false opts out",
			map[string]string{"DATABASE_URL": "postgres://u:p@h/d", "DATABASE_SSL": "false"},
			"postgres://u:p@h/d?sslmode=disable",
		},
		{
			"an explicit sslmode beats DATABASE_SSL=false",
			map[string]string{"DATABASE_URL": "postgres://u:p@h/d?sslmode=require", "DATABASE_SSL": "false"},
			"postgres://u:p@h/d?sslmode=require",
		},
		{
			"an empty DATABASE_URL is unset, as compose passes it",
			map[string]string{"DATABASE_URL": ""},
			"postgres://postgres:postgres@localhost:5432/epb_test_go_development?sslmode=disable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadConfig(env(with(tc.env)), noRevision)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.DatabaseURL != tc.want {
				t.Errorf("DatabaseURL\n got %s\nwant %s", cfg.DatabaseURL, tc.want)
			}
		})
	}
}

func TestADatabaseURLThatIsNotAPostgresURLIsRefused(t *testing.T) {
	for _, bad := range []string{
		"mysql://u:secretpw@h/d", "host=h password=secretpw dbname=d", "u:secretpw@h/d", "postgres://u:secretpw@/d", "postgres://",
	} {
		t.Run(bad, func(t *testing.T) {
			_, err := LoadConfig(env(with(map[string]string{"DATABASE_URL": bad})), noRevision)
			if err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
				t.Errorf("DATABASE_URL=%q: err = %v", bad, err)
			}
			// The value can carry a password, so it must not be echoed.
			if err != nil && strings.Contains(err.Error(), "secretpw") {
				t.Errorf("the error echoes the password: %v", err)
			}
		})
	}
}

// PGPORT only matters when DATABASE_URL is unset, and an unusable one is
// refused at boot rather than left to fail as a connection error.
func TestAnInvalidPGPortIsRefused(t *testing.T) {
	for _, bad := range []string{"abc", "0", "65536", "54 32"} {
		t.Run(bad, func(t *testing.T) {
			_, err := LoadConfig(env(with(map[string]string{"PGPORT": bad})), noRevision)
			if err == nil || !strings.Contains(err.Error(), "PGPORT") {
				t.Errorf("PGPORT=%q: err = %v, want a refusal naming PGPORT", bad, err)
			}
		})
	}
	// With a DATABASE_URL the PG* variables are not consulted at all.
	if _, err := LoadConfig(env(with(map[string]string{"PGPORT": "abc", "DATABASE_URL": "postgres://u:p@h/d"})), noRevision); err != nil {
		t.Errorf("PGPORT must be ignored when DATABASE_URL is set: %v", err)
	}
}
